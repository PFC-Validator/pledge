package keeper

import (
	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/marketrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway/market"
)

// InitGenesis restores the module's state. It refuses state that disagrees
// with itself or with the coins in custody, so x/bank and the liquidation
// queues must have started first.
func (k *Keeper) InitGenesis(ctx sdk.Context, g types.GenesisState) error {
	if err := g.Validate(); err != nil {
		return err
	}
	return market.Atomic(ctx, func(ctx sdk.Context) error {
		if err := k.Params.Set(ctx, g.Params); err != nil {
			return err
		}
		if err := k.BlockWork.Set(ctx, 0); err != nil {
			return err
		}
		for _, m := range g.Markets {
			m.Custody = k.escrow.Address(m.Id).String()
			if err := k.backed(ctx, m); err != nil {
				return err
			}
			if err := k.checkQueue(ctx, m.Id, m.Terms, m.Config); err != nil {
				return err
			}
			if err := k.Markets.Set(ctx, m.Id, m); err != nil {
				return err
			}
			if m.Lifecycle == types.Lifecycle_LIFECYCLE_SETTLEMENT_ONLY {
				if err := k.Due.Set(ctx, collections.Join(m.PriceAfterUnixTime, m.Id)); err != nil {
					return err
				}
			}
		}
		if err := market.Import(ctx, k.Configs, g.Configs, func(c types.ConfigRecord) numberKey { return collections.Join(c.Market, c.Config.Version) }); err != nil {
			return err
		}
		if err := market.Import(ctx, k.Pending, g.PendingConfigs, func(p types.PendingConfig) string { return p.Market }); err != nil {
			return err
		}
		if err := market.Import(ctx, k.Positions, g.Positions, func(p types.Position) positionKey { return collections.Join(p.Market, p.Borrower) }); err != nil {
			return err
		}
		if err := market.Import(ctx, k.Liquidations, g.Liquidations, func(l types.Liquidation) numberKey { return collections.Join(l.Market, l.Id) }); err != nil {
			return err
		}
		if err := market.Import(ctx, k.Events, g.Events, func(e types.MarketEvent) numberKey { return collections.Join(e.Market, e.Id) }); err != nil {
			return err
		}
		for _, e := range g.Events {
			if !e.Open() {
				continue
			}
			if err := k.OpenEvents.Set(ctx, e.Market, e.Id); err != nil {
				return err
			}
			if err := k.Due.Set(ctx, collections.Join(e.EffectiveUnixTime, e.Market)); err != nil {
				return err
			}
		}
		return k.Operations.Import(ctx, g.Operations)
	})
}

// ExportGenesis returns the module's whole state. How many liquidations the
// block had is left out, because the next block starts from zero.
func (k *Keeper) ExportGenesis(ctx sdk.Context) (*types.GenesisState, error) {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	g := &types.GenesisState{Params: params}
	if g.Markets, err = market.Values(ctx, k.Markets); err != nil {
		return nil, err
	}
	if g.Configs, err = market.Values(ctx, k.Configs); err != nil {
		return nil, err
	}
	if g.PendingConfigs, err = market.Values(ctx, k.Pending); err != nil {
		return nil, err
	}
	if g.Positions, err = market.Values(ctx, k.Positions); err != nil {
		return nil, err
	}
	if g.Liquidations, err = market.Values(ctx, k.Liquidations); err != nil {
		return nil, err
	}
	if g.Events, err = market.Values(ctx, k.Events); err != nil {
		return nil, err
	}
	g.Operations, err = k.Operations.Export(ctx)
	return g, err
}

// CheckInvariant compares every record with the others and with custody.
func (k *Keeper) CheckInvariant(ctx sdk.Context) error {
	g, err := k.ExportGenesis(ctx)
	if err != nil {
		return err
	}
	if err := g.Validate(); err != nil {
		return err
	}
	for _, m := range g.Markets {
		if err := k.backed(ctx, m); err != nil {
			return err
		}
	}
	return nil
}
