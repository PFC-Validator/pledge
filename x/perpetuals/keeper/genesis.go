package keeper

import (
	"bytes"
	"errors"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/perpetuals/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/market"
)

// InitGenesis restores the module's state. It refuses state that disagrees
// with itself or with the coins in custody, so x/bank and
// x/intents must have started first.
func (k *Keeper) InitGenesis(ctx sdk.Context, g types.GenesisState) error {
	if err := g.Validate(); err != nil {
		return err
	}
	return market.Atomic(ctx, func(ctx sdk.Context) error {
		if err := k.Params.Set(ctx, g.Params); err != nil {
			return err
		}
		terms := make(map[string]types.Terms, len(g.Markets))
		for _, m := range g.Markets {
			m.Custody = k.escrow.Address(m.Id).String()
			if err := k.backed(ctx, m); err != nil {
				return err
			}
			if err := k.save(ctx, m); err != nil {
				return err
			}
			terms[m.Id] = m.Terms
		}
		for _, c := range g.PendingConfigs {
			// The approval was for these rules on this chain.
			commitment, err := types.Commitment(ctx.ChainID(), c.Market, terms[c.Market], c.Config)
			if err != nil {
				return err
			}
			if !bytes.Equal(commitment, c.Commitment) {
				return errorsmod.Wrapf(pledgeway.ErrConflict, "the pending config of market %s has another commitment", c.Market)
			}
			if c.Approved {
				if err := k.ConfigDue.Set(ctx, collections.Join(c.EffectiveHeight, c.Market)); err != nil {
					return err
				}
			}
		}
		for _, p := range g.Positions {
			if p.Lots != 0 {
				if err := k.Open.Set(ctx, collections.Join(p.Market, p.Trader)); err != nil {
					return err
				}
			}
		}
		for _, o := range g.Orders {
			if err := k.checkOrder(ctx, o); err != nil {
				return err
			}
		}
		return errors.Join(
			market.Import(ctx, k.Configs, g.Configs, func(c types.ConfigRecord) numberKey { return collections.Join(c.Market, c.Config.Version) }),
			market.Import(ctx, k.Pending, g.PendingConfigs, func(c types.PendingConfig) string { return c.Market }),
			market.Import(ctx, k.Positions, g.Positions, func(p types.Position) pairKey { return collections.Join(p.Market, p.Trader) }),
			market.Import(ctx, k.Orders, g.Orders, func(o types.Order) string { return o.Id }),
			market.Import(ctx, k.Fills, g.Fills, func(f types.Fill) pairKey { return collections.Join(f.Market, f.Id) }),
			market.Import(ctx, k.Epochs, g.Epochs, func(e types.FundingEpoch) numberKey { return collections.Join(e.Market, e.Last) }),
			market.Import(ctx, k.Liquidations, g.Liquidations, func(l types.Liquidation) numberKey { return collections.Join(l.Market, l.Id) }),
			market.Import(ctx, k.CancelMarks, g.CancelMarks, func(c types.CancelMark) pairKey { return collections.Join(c.Trader, c.OrderId) }),
			k.Operations.Import(ctx, g.Operations),
		)
	})
}

// checkOrder compares an order with what its trader signed and what is left of
// it in x/intents.
func (k *Keeper) checkOrder(ctx sdk.Context, o types.Order) error {
	i, err := k.intents.GetIntent(ctx, o.Id)
	if err != nil {
		return err
	}
	signed, err := types.DecodeOrder(i.Doc)
	if err != nil {
		return err
	}
	left := sdkmath.NewIntFromUint64(o.Lots - o.Filled)
	if signed != o.Terms || i.Doc.Principal != o.Trader || !i.Doc.Quantity.Equal(sdkmath.NewIntFromUint64(o.Lots)) || !i.Remaining.Equal(left) {
		return errorsmod.Wrapf(pledgeway.ErrConflict, "order %s is not what was signed", o.Id)
	}
	return nil
}

// ExportGenesis returns the module's whole state.
func (k *Keeper) ExportGenesis(ctx sdk.Context) (*types.GenesisState, error) {
	g := &types.GenesisState{}
	var errs [11]error
	g.Params, errs[0] = k.Params.Get(ctx)
	g.Markets, errs[1] = market.Values(ctx, k.Markets)
	g.Configs, errs[2] = market.Values(ctx, k.Configs)
	g.PendingConfigs, errs[3] = market.Values(ctx, k.Pending)
	g.Positions, errs[4] = market.Values(ctx, k.Positions)
	g.Orders, errs[5] = market.Values(ctx, k.Orders)
	g.Fills, errs[6] = market.Values(ctx, k.Fills)
	g.Epochs, errs[7] = market.Values(ctx, k.Epochs)
	g.Liquidations, errs[8] = market.Values(ctx, k.Liquidations)
	g.CancelMarks, errs[9] = market.Values(ctx, k.CancelMarks)
	g.Operations, errs[10] = k.Operations.Export(ctx)
	return g, errors.Join(errs[:]...)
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
