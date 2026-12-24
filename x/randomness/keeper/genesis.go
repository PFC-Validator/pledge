package keeper

import (
	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/randomness/types"
)

// InitGenesis checks the whole state, every signature included, and loads it.
func (k *Keeper) InitGenesis(ctx sdk.Context, g types.GenesisState) error {
	if err := g.Verify(ctx.ChainID(), ctx.BlockHeight()); err != nil {
		return err
	}
	if err := k.Params.Set(ctx, g.Params); err != nil {
		return err
	}
	for _, e := range g.Epochs {
		if err := k.Epochs.Set(ctx, e.Number, e); err != nil {
			return err
		}
	}
	for _, r := range g.Rounds {
		id := collections.Join(r.Epoch, r.Number)
		if err := k.Rounds.Set(ctx, id, r); err != nil {
			return err
		}
		if r.Status == types.RoundStatus_ROUND_STATUS_PENDING {
			if err := k.Pending.Set(ctx, id); err != nil {
				return err
			}
		}
	}
	for _, s := range g.Shares {
		if err := k.Shares.Set(ctx, collections.Join3(s.Epoch, s.Round, s.Index), s.Signature); err != nil {
			return err
		}
	}
	for _, d := range g.Draws {
		if err := k.Draws.Set(ctx, d.Request.Draw, d); err != nil {
			return err
		}
	}
	for _, a := range g.Audits {
		if err := k.Audits.Set(ctx, a.Draw, a.Population); err != nil {
			return err
		}
	}
	for _, m := range g.Months {
		if err := k.Months.Set(ctx, m.Period, m.FirstHeight); err != nil {
			return err
		}
	}
	// A new chain is in its first month from here on.
	if len(g.Months) == 0 {
		return k.BeginBlocker(ctx)
	}
	return nil
}

// ExportGenesis returns the whole state.
func (k *Keeper) ExportGenesis(ctx sdk.Context) (*types.GenesisState, error) {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	g := &types.GenesisState{Params: params}
	if g.Epochs, err = values(ctx, k.Epochs); err != nil {
		return nil, err
	}
	if g.Rounds, err = values(ctx, k.Rounds); err != nil {
		return nil, err
	}
	if g.Draws, err = values(ctx, k.Draws); err != nil {
		return nil, err
	}
	// A module without an epoch exports its default state, so that a chain that
	// never used it can still restart at height zero. Its months start again on
	// import, and an audit then refuses what was funded before.
	if len(g.Epochs) == 0 {
		return g, nil
	}
	err = k.Months.Walk(ctx, nil, func(period string, first int64) (bool, error) {
		g.Months = append(g.Months, types.Month{Period: period, FirstHeight: first})
		return false, nil
	})
	if err != nil {
		return nil, err
	}
	err = k.Shares.Walk(ctx, nil, func(key collections.Triple[uint64, uint64, uint32], signature []byte) (bool, error) {
		g.Shares = append(g.Shares, types.StoredShare{Epoch: key.K1(), Round: key.K2(), Index: key.K3(), Signature: signature})
		return false, nil
	})
	if err != nil {
		return nil, err
	}
	err = k.Audits.Walk(ctx, nil, func(draw string, p types.Population) (bool, error) {
		g.Audits = append(g.Audits, types.Audit{Draw: draw, Population: p})
		return false, nil
	})
	return g, err
}

func values[K, V any](ctx sdk.Context, m collections.Map[K, V]) ([]V, error) {
	it, err := m.Iterate(ctx, nil)
	if err != nil {
		return nil, err
	}
	return it.Values()
}
