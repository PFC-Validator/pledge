package keeper

import (
	"context"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/policy/types"
)

// InitGenesis checks the whole state and then loads it.
func (k *Keeper) InitGenesis(ctx sdk.Context, g types.GenesisState) error {
	if err := g.Validate(); err != nil {
		return err
	}
	if err := k.Params.Set(ctx, g.Params); err != nil {
		return err
	}
	if err := k.NextChange.Set(ctx, g.NextChangeId); err != nil {
		return err
	}
	// Versions come in order, so the last one written is the current one.
	for _, r := range g.Rules {
		if err := k.RulesVersions.Set(ctx, r.Scope, r.Version); err != nil {
			return err
		}
	}
	for _, load := range []func() error{
		func() error {
			return load(ctx, k.Namespaces, g.Namespaces, func(n types.Namespace) string { return n.Name })
		},
		func() error {
			return load(ctx, k.Rules, g.Rules, func(r types.Rules) collections.Pair[string, uint64] {
				return collections.Join(r.Scope, r.Version)
			})
		},
		func() error {
			return load(ctx, k.Pauses, g.Pauses, func(p types.Pause) collections.Pair[string, string] {
				return collections.Join(p.Scope, p.Action)
			})
		},
		func() error {
			return load(ctx, k.Claims, g.ScopeClaims, func(c types.ScopeClaim) string { return c.Scope })
		},
		func() error { return load(ctx, k.BlockedWallets, g.BlockedWallets, blockedKey) },
		func() error {
			return load(ctx, k.Beneficiaries, g.Beneficiaries, func(b types.Beneficiary) collections.Pair[string, string] {
				return collections.Join(b.Scope, b.Address)
			})
		},
		func() error {
			return load(ctx, k.Changes, g.Changes, func(c types.PendingChange) uint64 { return c.Id })
		},
		func() error { return load(ctx, k.Feeds, g.Feeds, func(f types.Feed) string { return f.Id }) },
		func() error {
			return load(ctx, k.FeedEntries, g.FeedEntries, func(e types.FeedEntry) collections.Pair[string, string] {
				return collections.Join(e.Feed, e.Address)
			})
		},
		func() error {
			return load(ctx, k.Budgets, g.Budgets, func(b types.BudgetState) collections.Pair[string, string] {
				return collections.Join(b.Scope, b.Denom)
			})
		},
		func() error {
			return load(ctx, k.Holds, g.BudgetHolds, func(h types.BudgetHold) string { return h.Operation })
		},
	} {
		if err := load(); err != nil {
			return err
		}
	}
	for _, r := range g.Rules {
		current, err := k.rules(ctx, r.Scope)
		if err != nil {
			return err
		}
		if r.Version != current.Version {
			continue
		}
		if err := k.requireFeeds(ctx, current); err != nil {
			return err
		}
	}
	return nil
}

func load[K, V any](ctx context.Context, m collections.Map[K, V], values []V, key func(V) K) error {
	for _, v := range values {
		if err := m.Set(ctx, key(v), v); err != nil {
			return err
		}
	}
	return nil
}

func dump[K, V any](ctx context.Context, m collections.Map[K, V], out *[]V) error {
	it, err := m.Iterate(ctx, nil)
	if err != nil {
		return err
	}
	*out, err = it.Values()
	return err
}

// ExportGenesis returns the whole state in key order.
func (k *Keeper) ExportGenesis(ctx sdk.Context) (*types.GenesisState, error) {
	var g types.GenesisState
	var err error
	if g.Params, err = k.Params.Get(ctx); err != nil {
		return nil, err
	}
	if g.NextChangeId, err = k.NextChange.Get(ctx); err != nil {
		return nil, err
	}
	for _, dump := range []func() error{
		func() error { return dump(ctx, k.Namespaces, &g.Namespaces) },
		func() error { return dump(ctx, k.Claims, &g.ScopeClaims) },
		func() error { return dump(ctx, k.Rules, &g.Rules) },
		func() error { return dump(ctx, k.Pauses, &g.Pauses) },
		func() error { return dump(ctx, k.BlockedWallets, &g.BlockedWallets) },
		func() error { return dump(ctx, k.Beneficiaries, &g.Beneficiaries) },
		func() error { return dump(ctx, k.Changes, &g.Changes) },
		func() error { return dump(ctx, k.Feeds, &g.Feeds) },
		func() error { return dump(ctx, k.FeedEntries, &g.FeedEntries) },
		func() error { return dump(ctx, k.Budgets, &g.Budgets) },
		func() error { return dump(ctx, k.Holds, &g.BudgetHolds) },
	} {
		if err := dump(); err != nil {
			return nil, err
		}
	}
	return &g, nil
}
