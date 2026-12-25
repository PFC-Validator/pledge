package keeper

import (
	"context"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/intents/types"
)

// InitGenesis restores exported state. It refuses a type whose handler this
// binary lacks, because its open intents could be neither filled nor closed.
func (k *Keeper) InitGenesis(ctx sdk.Context, g types.GenesisState) error {
	if err := g.Validate(); err != nil {
		return err
	}
	if err := k.Params.Set(ctx, g.Params); err != nil {
		return err
	}
	for _, t := range g.Types {
		if _, err := k.handler(t.Handler); err != nil {
			return err
		}
		if err := k.Types.Set(ctx, keyOfType(t.Name, t.Version), t); err != nil {
			return err
		}
	}
	for _, i := range g.Intents {
		if err := k.Intents.Set(ctx, i.Id, i); err != nil {
			return err
		}
	}
	for _, f := range g.Fills {
		if err := k.Fills.Set(ctx, collections.Join(f.IntentId, f.FillId), f); err != nil {
			return err
		}
	}
	for _, n := range g.Nonces {
		if err := k.Nonces.Set(ctx, collections.Join(n.Principal, n.Nonce), n.IntentId); err != nil {
			return err
		}
	}
	return nil
}

func values[K, V any](ctx context.Context, m collections.Map[K, V]) ([]V, error) {
	it, err := m.Iterate(ctx, nil)
	if err != nil {
		return nil, err
	}
	return it.Values()
}

// ExportGenesis returns the whole state in key order.
func (k *Keeper) ExportGenesis(ctx sdk.Context) (*types.GenesisState, error) {
	g := &types.GenesisState{}
	var err error
	if g.Params, err = k.Params.Get(ctx); err != nil {
		return nil, err
	}
	if g.Types, err = values(ctx, k.Types); err != nil {
		return nil, err
	}
	if g.Intents, err = values(ctx, k.Intents); err != nil {
		return nil, err
	}
	if g.Fills, err = values(ctx, k.Fills); err != nil {
		return nil, err
	}
	err = k.Nonces.Walk(ctx, nil, func(key pairKey, id string) (bool, error) {
		g.Nonces = append(g.Nonces, types.UsedNonce{Principal: key.K1(), Nonce: key.K2(), IntentId: id})
		return false, nil
	})
	return g, err
}
