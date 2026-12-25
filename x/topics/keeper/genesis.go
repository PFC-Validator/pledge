package keeper

import (
	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/topics/types"
)

// InitGenesis loads the logs, the commands and the used IDs. The indexes are
// derived from them.
func (k *Keeper) InitGenesis(ctx sdk.Context, g types.GenesisState) error {
	if err := g.Validate(); err != nil {
		return err
	}
	if err := k.Params.Set(ctx, g.Params); err != nil {
		return err
	}
	for _, t := range g.Topics {
		if err := k.setTopic(ctx, t); err != nil {
			return err
		}
	}
	for _, e := range g.Entries {
		if err := k.Entries.Set(ctx, collections.Join(e.Topic, e.Sequence), e); err != nil {
			return err
		}
	}
	for _, c := range g.Commands {
		if err := k.setCommand(ctx, c, types.CommandState_COMMAND_STATE_UNSPECIFIED); err != nil {
			return err
		}
	}
	for _, c := range g.TestCounts {
		if err := k.TestCounts.Set(ctx, c.Key, c.Count); err != nil {
			return err
		}
	}
	return k.Operations.Import(ctx, g.Operations)
}

// ExportGenesis returns the whole state in key order.
func (k *Keeper) ExportGenesis(ctx sdk.Context) (*types.GenesisState, error) {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	g := &types.GenesisState{Params: params}
	if g.Topics, err = values(ctx, k.Topics); err != nil {
		return nil, err
	}
	if g.Entries, err = values(ctx, k.Entries); err != nil {
		return nil, err
	}
	if g.Commands, err = values(ctx, k.Commands); err != nil {
		return nil, err
	}
	if g.Operations, err = k.Operations.Export(ctx); err != nil {
		return nil, err
	}
	err = k.TestCounts.Walk(ctx, nil, func(key string, count uint64) (bool, error) {
		g.TestCounts = append(g.TestCounts, types.TestCount{Key: key, Count: count})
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
