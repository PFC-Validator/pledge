package keeper

import (
	"context"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// InitGenesis checks the whole state and then loads it. The indexes are built
// again from the records.
func (k *Keeper) InitGenesis(ctx sdk.Context, g types.GenesisState) error {
	if err := g.Validate(); err != nil {
		return err
	}
	// Delays and windows count in heights, and every digest names the chain.
	if h := g.LatestHeight(); h > ctx.BlockHeight() {
		return errorsmod.Wrapf(pledgeway.ErrState, "the state is from height %d, so the chain cannot start at %d", h, ctx.BlockHeight())
	}
	for _, s := range g.Scopes {
		if s.ChainId != ctx.ChainID() {
			return errorsmod.Wrapf(pledgeway.ErrState, "scope %s belongs to chain %s", s.Id, s.ChainId)
		}
	}
	if err := k.Params.Set(ctx, g.Params); err != nil {
		return err
	}
	if err := k.NextIncident.Set(ctx, g.NextIncidentId); err != nil {
		return err
	}
	if err := k.NextRecovery.Set(ctx, g.NextRecoveryId); err != nil {
		return err
	}
	current := map[string]uint64{}
	for _, s := range g.Scopes {
		current[s.Id] = s.Version
	}
	for _, load := range []func() error{
		func() error { return load(ctx, k.Scopes, g.Scopes, func(s types.Scope) string { return s.Id }) },
		func() error {
			for _, v := range g.Versions {
				if err := k.setVersion(ctx, v); err != nil {
					return err
				}
				if v.Parent != "" && current[v.Scope] == v.Version {
					if err := k.Children.Set(ctx, collections.Join(v.Parent, v.Scope)); err != nil {
						return err
					}
				}
			}
			return nil
		},
		func() error {
			return load(ctx, k.Pending, g.PendingVersions, func(p types.PendingVersion) string { return p.Next.Scope })
		},
		func() error {
			return load(ctx, k.Streams, g.Streams, func(s types.Stream) pairKey {
				return collections.Join(s.Scope, streamName(s.Signal, s.Stream))
			})
		},
		func() error {
			return load(ctx, k.Records, g.SignalRecords, func(r types.SignalRecord) recordKey {
				return collections.Join3(r.Scope, streamName(r.Observation.Signal, r.Stream), r.Observation.Revision)
			})
		},
		func() error {
			return load(ctx, k.Usages, g.Usages, func(u types.BudgetUsage) pairKey { return collections.Join(u.Scope, u.Budget) })
		},
		func() error {
			return load(ctx, k.Reached, g.Reached, func(r types.Reached) pairKey { return collections.Join(r.Scope, r.Trigger) })
		},
		func() error { return k.loadOperations(ctx, g.Operations) },
		func() error {
			for _, i := range g.Incidents {
				if err := k.ScopeIncidents.Set(ctx, collections.Join(i.Scope, i.Id)); err != nil {
					return err
				}
			}
			return load(ctx, k.Incidents, g.Incidents, func(i types.Incident) uint64 { return i.Id })
		},
		func() error {
			return load(ctx, k.Reconciliations, g.Reconciliations, func(r types.Reconciliation) string { return r.Scope })
		},
		func() error {
			return load(ctx, k.Recoveries, g.Recoveries, func(r types.Recovery) uint64 { return r.Id })
		},
		func() error {
			for _, d := range g.Due {
				if err := k.schedule(ctx, d.Height, d.Scope); err != nil {
					return err
				}
			}
			return nil
		},
	} {
		if err := load(); err != nil {
			return err
		}
	}
	return nil
}

func (k *Keeper) loadOperations(ctx sdk.Context, ops []types.Operation) error {
	for _, op := range ops {
		if err := k.Operations.Set(ctx, collections.Join3(op.Scope, op.Action, op.Operation), op); err != nil {
			return err
		}
		if op.Leg != "" {
			if err := k.Legs.Set(ctx, collections.Join(op.Scope, op.Leg), collections.Join(op.Action, op.Operation)); err != nil {
				return err
			}
		}
		if op.State == types.OperationState_OPERATION_STATE_RESERVED {
			if err := k.setOpen(ctx, op, true); err != nil {
				return err
			}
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
	if g.NextIncidentId, err = k.NextIncident.Get(ctx); err != nil {
		return nil, err
	}
	if g.NextRecoveryId, err = k.NextRecovery.Get(ctx); err != nil {
		return nil, err
	}
	for _, dump := range []func() error{
		func() error { return dump(ctx, k.Scopes, &g.Scopes) },
		func() error { return dump(ctx, k.Versions, &g.Versions) },
		func() error { return dump(ctx, k.Pending, &g.PendingVersions) },
		func() error { return dump(ctx, k.Streams, &g.Streams) },
		func() error { return dump(ctx, k.Records, &g.SignalRecords) },
		func() error { return dump(ctx, k.Usages, &g.Usages) },
		func() error { return dump(ctx, k.Reached, &g.Reached) },
		func() error { return dump(ctx, k.Operations, &g.Operations) },
		func() error { return dump(ctx, k.Incidents, &g.Incidents) },
		func() error { return dump(ctx, k.Reconciliations, &g.Reconciliations) },
		func() error { return dump(ctx, k.Recoveries, &g.Recoveries) },
		func() error {
			it, err := k.Due.Iterate(ctx, nil)
			if err != nil {
				return err
			}
			keys, err := it.Keys()
			for _, key := range keys {
				g.Due = append(g.Due, types.DueEntry{Height: key.K1(), Scope: key.K2()})
			}
			return err
		},
	} {
		if err := dump(); err != nil {
			return nil, err
		}
	}
	return &g, nil
}
