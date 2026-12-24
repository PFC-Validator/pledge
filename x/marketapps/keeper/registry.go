package keeper

import (
	"bytes"
	"errors"
	"strconv"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/marketapps/types"
	marketexecution "github.com/terra-money/core/v2/x/marketexecution/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	"github.com/terra-money/core/v2/x/pledgeway/market"
)

// requireOwner takes the namespace's owner of today, so an app always goes
// with its namespace.
func (k *Keeper) requireOwner(ctx sdk.Context, app, account string) (sdk.AccAddress, error) {
	if _, _, err := pledgeway.ParseRef(app, types.Ceilings().MaxIdLength); err != nil {
		return nil, err
	}
	owner, err := k.policy.NamespaceOwner(ctx, pledgeway.Namespace(app))
	if err != nil {
		return nil, err
	}
	if owner.String() != account {
		return nil, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%.80q does not own the namespace of %s", account, app)
	}
	return owner, nil
}

// PublishVersion adds an app's next version. It gives the app no authority
// over a market, a vault or a user. The same version again changes nothing.
func (k *Keeper) PublishVersion(ctx sdk.Context, msg *types.MsgPublishVersion) (existing bool, err error) {
	owner, err := k.requireOwner(ctx, msg.App, msg.Owner)
	if err != nil {
		return false, err
	}
	if old, found, err := market.Lookup(ctx, k.Versions, collections.Join(msg.App, msg.Number)); err != nil {
		return false, err
	} else if found {
		if same, err := sameRelease(old.Release, msg.Release); err != nil || same {
			return same, err
		}
		return false, errorsmod.Wrapf(pledgeway.ErrConflict, "version %d of %s", msg.Number, msg.App)
	}
	params, err := k.Params.Get(ctx)
	if err != nil {
		return false, err
	}
	if _, _, err := pledgeway.ParseRef(msg.App, params.MaxIdLength); err != nil {
		return false, err
	}
	if err := msg.Release.Validate(msg.App, params); err != nil {
		return false, err
	}
	return false, market.Atomic(ctx, func(ctx sdk.Context) error {
		app, found, err := market.Lookup(ctx, k.Apps, msg.App)
		if err != nil {
			return err
		}
		if !found {
			// Otherwise someone else could write the app's first policy rules.
			if err := k.policy.ClaimScope(ctx, msg.App, owner); err != nil {
				return err
			}
			app = types.App{Id: msg.App, RegisteredHeight: ctx.BlockHeight()}
		}
		if msg.Number != app.Latest+1 {
			return errorsmod.Wrapf(pledgeway.ErrState, "the next version of %s is %d", app.Id, app.Latest+1)
		}
		app.Latest++
		v := types.Version{App: app.Id, Number: app.Latest, Release: msg.Release, PublishedHeight: ctx.BlockHeight()}
		if err := k.checkRelease(ctx, v); err != nil {
			return err
		}
		emit(ctx, types.EventPublished, app.Id, attribute(types.AttributeVersion, number(v.Number)))
		return errors.Join(k.Apps.Set(ctx, app.Id, app), k.setVersion(ctx, v))
	})
}

func sameRelease(a, b types.Release) (bool, error) {
	x, err := a.Marshal()
	if err != nil {
		return false, err
	}
	y, err := b.Marshal()
	return bytes.Equal(x, y), err
}

// setVersion stores a version and binds its intent types.
func (k *Keeper) setVersion(ctx sdk.Context, v types.Version) error {
	for _, i := range v.Release.Intents {
		if err := k.Bindings.Set(ctx, collections.Join(i.Type, i.Version), types.Binding{Intent: i, App: v.App, Version: v.Number}); err != nil {
			return err
		}
	}
	return k.Versions.Set(ctx, collections.Join(v.App, v.Number), v)
}

// checkRelease compares what a release declares with the chain.
func (k *Keeper) checkRelease(ctx sdk.Context, v types.Version) error {
	for _, i := range v.Release.Intents {
		t, err := k.intents.GetType(ctx, i.Type, i.Version)
		if err != nil {
			return err
		}
		switch t.Handler {
		case expected.HandlerOrder, expected.HandlerQuote, expected.HandlerAccept:
		default:
			return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "intents of %s do not trade in the shared markets", i.Type)
		}
		if has, err := k.Bindings.Has(ctx, collections.Join(i.Type, i.Version)); err != nil {
			return err
		} else if has {
			return errorsmod.Wrapf(pledgeway.ErrConflict, "%s version %d belongs to another app version", i.Type, i.Version)
		}
		if app, err := k.owner(ctx, i.Type); err != nil {
			return err
		} else if app != "" && app != v.App {
			return errorsmod.Wrapf(pledgeway.ErrConflict, "%s belongs to app %s", i.Type, app)
		}
	}
	for _, id := range v.Release.Markets {
		if id == marketexecution.QuoteMarket {
			continue
		}
		m, err := k.markets.Market(ctx, id)
		if err != nil {
			return err
		}
		for _, denom := range []string{m.BaseDenom, m.QuoteDenom} {
			if _, ok := v.Release.Limit(denom); !ok {
				return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "market %s trades %s, which has no limit", id, denom)
			}
		}
	}
	return k.checkCode(ctx, v.Release)
}

// checkCode requires that every contract still runs the declared code.
func (k *Keeper) checkCode(ctx sdk.Context, r types.Release) error {
	for _, c := range r.Contracts {
		id, checksum, found := k.contracts.ContractCode(ctx, sdk.MustAccAddressFromBech32(c.Address))
		if !found || id != c.CodeId || !bytes.Equal(checksum, c.Checksum) {
			return pledgeway.WithReasons(errorsmod.Wrapf(pledgeway.ErrState, "contract %s does not run code %d with checksum %x", c.Address, c.CodeId, c.Checksum), types.ReasonCode)
		}
	}
	return nil
}

// RetireVersion stops new intents for good. Open ones can still trade, be
// cancelled and expire, so that nobody has to move in a hurry.
func (k *Keeper) RetireVersion(ctx sdk.Context, msg *types.MsgRetireVersion) error {
	if _, err := k.requireOwner(ctx, msg.App, msg.Owner); err != nil {
		return err
	}
	v, err := k.version(ctx, msg.App, msg.Number)
	if err != nil || v.Retired {
		return err
	}
	v.Retired = true
	emit(ctx, types.EventRetired, v.App, attribute(types.AttributeVersion, number(v.Number)))
	return k.Versions.Set(ctx, collections.Join(v.App, v.Number), v)
}

// SetListing records governance's decision about one version. The next version
// needs its own.
func (k *Keeper) SetListing(ctx sdk.Context, msg *types.MsgSetListing) error {
	if msg.Authority != k.authority {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "only %s may list an app", k.authority)
	}
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	if msg.Listed != (msg.Reference != "") || len(msg.Reference) > int(params.MaxTextLength) {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "a listing, and only a listing, has a reference of up to %d bytes", params.MaxTextLength)
	}
	v, err := k.version(ctx, msg.App, msg.Number)
	if err != nil {
		return err
	}
	v.Listed, v.ListingReference = msg.Listed, msg.Reference
	emit(ctx, types.EventListed, v.App,
		attribute(types.AttributeVersion, number(v.Number)),
		attribute(types.AttributeListed, strconv.FormatBool(v.Listed)),
		attribute(types.AttributeReference, v.ListingReference))
	return k.Versions.Set(ctx, collections.Join(v.App, v.Number), v)
}
