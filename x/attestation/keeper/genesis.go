package keeper

import (
	"strconv"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/attestation/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// InitGenesis loads the state and rebuilds the indexes. x/policy must come
// first, because every issuer belongs to a namespace.
func (k *Keeper) InitGenesis(ctx sdk.Context, g types.GenesisState) error {
	if err := g.Validate(); err != nil {
		return err
	}
	if err := k.Params.Set(ctx, g.Params); err != nil {
		return err
	}
	for _, i := range g.Issuers {
		if _, err := k.policy.NamespaceOwner(ctx, pledgeway.Namespace(i.Id)); err != nil {
			return errorsmod.Wrapf(err, "issuer %s", i.Id)
		}
		if err := notFuture(ctx, "issuer", i.Id, i.RegisteredHeight); err != nil {
			return err
		}
		if err := k.Issuers.Set(ctx, i.Id, i); err != nil {
			return err
		}
	}
	for _, key := range g.Keys {
		if err := notFuture(ctx, "key", key.KeyId, key.ValidFromHeight, key.RetiredHeight, key.CompromisedHeight); err != nil {
			return err
		}
		if err := k.Keys.Set(ctx, collections.Join(key.Issuer, key.KeyId), key); err != nil {
			return err
		}
		if err := k.PublicKeys.Set(ctx, collections.Join(key.Issuer, key.PublicKey), key.KeyId); err != nil {
			return err
		}
	}
	for _, a := range g.Attestations {
		if a.Statement.ChainId != ctx.ChainID() {
			return errorsmod.Wrapf(pledgeway.ErrEvidence, "attestation %s is for chain %s", a.Id, a.Statement.ChainId)
		}
		if err := notFuture(ctx, "attestation", a.Id, a.AcceptedHeight, a.RevokedHeight); err != nil {
			return err
		}
		if err := k.index(ctx, a); err != nil {
			return err
		}
		if a.CorrectedBy != "" {
			continue
		}
		if err := k.Sources.Set(ctx, sourceKey(a.Statement), a.Id); err != nil {
			return err
		}
	}
	for _, s := range g.KeySweeps {
		if err := k.KeySweeps.Set(ctx, collections.Join(s.Issuer, s.KeyId), s); err != nil {
			return err
		}
	}
	for _, m := range g.ExpiryMarks {
		if err := notFuture(ctx, "expiry mark", strconv.FormatInt(m.UnixTime, 10), m.Height); err != nil {
			return err
		}
		if m.UnixTime > ctx.BlockTime().Unix() {
			return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "an expiry mark is later than the genesis time")
		}
		if err := k.ExpiryMarks.Set(ctx, m.UnixTime, m.Height); err != nil {
			return err
		}
	}
	return nil
}

// notFuture refuses heights the chain has not reached. A chain that restarts
// from an export has to set initial_height, or old evidence would come back
// to life with every deadline further away.
func notFuture(ctx sdk.Context, kind, id string, heights ...int64) error {
	for _, h := range heights {
		if h > ctx.BlockHeight() {
			return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "%s %s has height %d and the chain starts at %d", kind, id, h, ctx.BlockHeight())
		}
	}
	return nil
}

// ExportGenesis returns the whole state in key order.
func (k *Keeper) ExportGenesis(ctx sdk.Context) (*types.GenesisState, error) {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	g := &types.GenesisState{Params: params}
	if g.Issuers, err = values(ctx, k.Issuers); err != nil {
		return nil, err
	}
	if g.Keys, err = values(ctx, k.Keys); err != nil {
		return nil, err
	}
	if g.Attestations, err = values(ctx, k.Attestations); err != nil {
		return nil, err
	}
	if g.KeySweeps, err = values(ctx, k.KeySweeps); err != nil {
		return nil, err
	}
	err = k.ExpiryMarks.Walk(ctx, nil, func(unixTime, height int64) (bool, error) {
		g.ExpiryMarks = append(g.ExpiryMarks, types.ExpiryMark{UnixTime: unixTime, Height: height})
		return false, nil
	})
	return g, err
}

func values[K, V any](ctx sdk.Context, m collections.Map[K, V]) (all []V, err error) {
	err = m.Walk(ctx, nil, func(_ K, v V) (bool, error) {
		all = append(all, v)
		return false, nil
	})
	return all, err
}
