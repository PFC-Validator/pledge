package keeper

import (
	"bytes"
	"errors"
	"slices"
	"strconv"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	transfertypes "github.com/cosmos/ibc-go/v11/modules/apps/transfer/types"
	channeltypes "github.com/cosmos/ibc-go/v11/modules/core/04-channel/types"
	ibctm "github.com/cosmos/ibc-go/v11/modules/light-clients/07-tendermint"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/routes/types"
)

// SetRoute stores the next version of a route. Storing the same version again
// changes nothing.
func (k *Keeper) SetRoute(ctx sdk.Context, msg *types.MsgSetRoute) error {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	if _, _, err := pledgeway.ParseRef(msg.Id, params.MaxIdLength); err != nil {
		return err
	}
	if err := msg.Config.Validate(params); err != nil {
		return err
	}
	v := types.RouteVersion{Route: msg.Id, Version: msg.Version, Config: msg.Config, Height: ctx.BlockHeight()}
	r, err := k.GetRoute(ctx, msg.Id)
	fresh := errors.Is(err, pledgeway.ErrNotFound)
	switch {
	case fresh:
		if _, err := k.ownsNamespace(ctx, msg.Owner, msg.Id); err != nil {
			return err
		}
		r = types.Route{Id: msg.Id, Owner: msg.Owner, CreatedHeight: ctx.BlockHeight()}
	case err != nil:
		return err
	case r.Owner != msg.Owner:
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%.80q does not own route %s", msg.Owner, r.Id)
	case msg.Version == r.LatestVersion:
		old, err := k.getVersion(ctx, r.Id, msg.Version)
		if err != nil {
			return err
		}
		if same, err := sameConfig(old.Config, msg.Config); err != nil || same {
			return err
		}
		return errorsmod.Wrapf(pledgeway.ErrConflict, "version %d of route %s", msg.Version, r.Id)
	}
	if msg.Version != r.LatestVersion+1 {
		return errorsmod.Wrapf(pledgeway.ErrConflict, "the next version of route %s is %d", r.Id, r.LatestVersion+1)
	}
	account, err := k.GetAccount(ctx, v.Config.Account)
	if err != nil {
		return err
	}
	// Otherwise anyone could make a route that spends from the account.
	if account.Owner != r.Owner {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%s does not own account %s", r.Owner, account.Id)
	}
	if !slices.Contains(account.Denoms, v.Config.Denom) {
		return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "account %s does not hold %s", account.Id, v.Config.Denom)
	}
	drawn, err := k.riskScopes(ctx, account.Id)
	if err != nil {
		return err
	}
	if !slices.Contains(drawn, routeScope(r.Id)) && len(drawn) > int(params.MaxListLength) {
		return errorsmod.Wrapf(pledgeway.ErrLimit, "account %s has %d routes already", account.Id, len(drawn)-1)
	}
	return atomic(ctx, func(ctx sdk.Context) error {
		if fresh {
			// Otherwise someone else could write the route's first rules.
			if err := k.policy.ClaimScope(ctx, r.Id, sdk.MustAccAddressFromBech32(r.Owner)); err != nil {
				return err
			}
		}
		r.LatestVersion = v.Version
		if err := k.Routes.Set(ctx, r.Id, r); err != nil {
			return err
		}
		if err := k.AccountRoutes.Set(ctx, collections.Join(account.Id, r.Id)); err != nil {
			return err
		}
		emit(ctx, types.EventRouteVersionSet, r.Id, sdk.NewAttribute(types.AttributeVersion, strconv.FormatUint(v.Version, 10)))
		return k.Versions.Set(ctx, collections.Join(r.Id, v.Version), v)
	})
}

func sameConfig(a, b types.RouteConfig) (bool, error) {
	x, err := a.Marshal()
	if err != nil {
		return false, err
	}
	y, err := b.Marshal()
	return bytes.Equal(x, y), err
}

// ActivateRoute chooses the version for new requests. Version zero stops new
// requests and sends, and lets packets that were sent finish.
func (k *Keeper) ActivateRoute(ctx sdk.Context, msg *types.MsgActivateRoute) error {
	r, err := k.GetRoute(ctx, msg.Id)
	if err != nil {
		return err
	}
	if r.Owner != msg.Owner {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%.80q does not own route %s", msg.Owner, r.Id)
	}
	if msg.Version != 0 {
		v, err := k.getVersion(ctx, r.Id, msg.Version)
		if err != nil {
			return err
		}
		if err := k.verifyCorridor(ctx, v.Config); err != nil {
			return err
		}
		if c := v.Config.Cctp; c != nil {
			if _, err := k.adapter(c.Adapter); err != nil {
				return err
			}
		}
	}
	if r.ActiveVersion == msg.Version {
		return nil
	}
	r.ActiveVersion = msg.Version
	emit(ctx, types.EventRouteActivated, r.Id, sdk.NewAttribute(types.AttributeVersion, strconv.FormatUint(msg.Version, 10)))
	return k.Routes.Set(ctx, r.Id, r)
}

// verifyCorridor checks what a configuration says about the channel and the
// asset against the chain. A channel or a denom with the right name can still
// lead somewhere else.
func (k *Keeper) verifyCorridor(ctx sdk.Context, c types.RouteConfig) error {
	mismatch := func(format string, args ...any) error {
		return pledgeway.WithReasons(errorsmod.Wrapf(pledgeway.ErrNotAllowed, format, args...), ReasonChannelMismatch)
	}
	channel, ok := k.channels.GetChannel(ctx, transfertypes.PortID, c.Ibc.Channel)
	switch {
	case !ok:
		return mismatch("there is no channel %s", c.Ibc.Channel)
	case channel.State != channeltypes.OPEN:
		return mismatch("channel %s is %s", c.Ibc.Channel, channel.State)
	case channel.Counterparty.PortId != transfertypes.PortID || channel.Counterparty.ChannelId != c.Ibc.CounterpartyChannel:
		return mismatch("channel %s leads to %s/%s", c.Ibc.Channel, channel.Counterparty.PortId, channel.Counterparty.ChannelId)
	}
	_, client, err := k.channels.GetChannelClientState(ctx, transfertypes.PortID, c.Ibc.Channel)
	if err != nil {
		return mismatch("channel %s has no client: %s", c.Ibc.Channel, err)
	}
	tm, ok := client.(*ibctm.ClientState)
	if !ok || tm.ChainId != c.Ibc.CounterpartyChainId {
		return mismatch("channel %s does not lead to chain %s", c.Ibc.Channel, c.Ibc.CounterpartyChainId)
	}
	token, err := k.transfer.TokenFromCoin(ctx, sdk.NewCoin(c.Denom, sdkmath.OneInt()))
	if err != nil {
		return mismatch("%s has no trace: %s", c.Denom, err)
	}
	if token.Denom.Path() != c.Trace {
		return mismatch("%s is %s, not %s", c.Denom, token.Denom.Path(), c.Trace)
	}
	return nil
}
