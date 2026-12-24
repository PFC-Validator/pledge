package keeper

import (
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/ticker/types"
)

// InitGenesis checks the whole state and then loads it. x/wasm must have
// loaded its contracts before.
func (k *Keeper) InitGenesis(ctx sdk.Context, g types.GenesisState) error {
	if err := g.Validate(); err != nil {
		return err
	}
	if err := k.Params.Set(ctx, g.Params); err != nil {
		return err
	}
	if err := k.NextID.Set(ctx, g.NextId); err != nil {
		return err
	}
	for _, t := range g.Targets {
		if t.LastHeight > ctx.BlockHeight() {
			return errorsmod.Wrapf(pledgeway.ErrState, "target %d was ticked at height %d, so the chain cannot start at %d", t.Id, t.LastHeight, ctx.BlockHeight())
		}
		contract, err := pledgeway.Address("contract", t.Contract)
		if err != nil {
			return err
		}
		if !k.wasm.HasContractInfo(ctx, contract) {
			return errorsmod.Wrapf(pledgeway.ErrNotFound, "contract %s of target %d", t.Contract, t.Id)
		}
		if err := k.Targets.Set(ctx, t.Id, t); err != nil {
			return err
		}
	}
	return nil
}

// ExportGenesis returns the whole state.
func (k *Keeper) ExportGenesis(ctx sdk.Context) (*types.GenesisState, error) {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	next, err := k.NextID.Get(ctx)
	if err != nil {
		return nil, err
	}
	targets, err := k.targets(ctx)
	return &types.GenesisState{Params: params, Targets: targets, NextId: next}, err
}
