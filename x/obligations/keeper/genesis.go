package keeper

import (
	"bytes"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	attestation "github.com/terra-money/core/v2/x/attestation/types"
	"github.com/terra-money/core/v2/x/obligations/types"
)

// each runs do for every record until one fails.
func each[T any](records []T, do func(T) error) func() error {
	return func() error {
		for _, r := range records {
			if err := do(r); err != nil {
				return err
			}
		}
		return nil
	}
}

func inOrder(steps ...func() error) error {
	for _, step := range steps {
		if err := step(); err != nil {
			return err
		}
	}
	return nil
}

// InitGenesis loads a state whose journal, totals and allocations agree and
// whose commitments are for this chain.
func (k *Keeper) InitGenesis(ctx sdk.Context, g types.GenesisState) error {
	if err := g.Validate(); err != nil {
		return err
	}
	return inOrder(
		func() error { return k.Params.Set(ctx, g.Params) },
		each(g.Obligations, func(o types.Obligation) error {
			o.Terms = o.Terms.Normalize()
			commitment, err := o.Terms.Commitment(ctx.ChainID(), o.Id)
			if err != nil {
				return err
			}
			if !bytes.Equal(commitment, o.Commitment) {
				return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "the commitment of obligation %s is not for its terms on chain %q", o.Id, ctx.ChainID())
			}
			if err := k.Terms.Set(ctx, o.Id, o.Terms); err != nil {
				return err
			}
			return k.save(ctx, o)
		}),
		each(g.TierPayments, func(p types.TierPayment) error {
			return k.Paid.Set(ctx, collections.Join(p.Obligation, p.Tier), p.Paid)
		}),
		each(g.Entries, func(e types.JournalEntry) error {
			return k.Entries.Set(ctx, collections.Join(e.Obligation, e.Sequence), e)
		}),
		each(g.SourceUses, func(u types.SourceUse) error {
			for _, a := range u.Allocations {
				if err := k.Allocations.Set(ctx, collections.Join3(u.Source, a.Obligation, a.Entry), a); err != nil {
					return err
				}
				if a.ReversedBy == 0 && attestation.IsAttestationID(u.Source) {
					if err := k.support(ctx, a.Obligation, u.Source); err != nil {
						return err
					}
				}
			}
			u.Allocations = nil
			return k.SourceUses.Set(ctx, u.Source, u)
		}),
		each(g.Sweeps, func(s types.Sweep) error { return k.Sweeps.Set(ctx, s.Source, s) }),
		each(g.Transfers, func(t types.Transfer) error { return k.Transfers.Set(ctx, t.Id, t) }),
		each(g.Exceptions, func(e types.Exception) error {
			if err := k.Exceptions.Set(ctx, e.Id, e); err != nil {
				return err
			}
			return k.index(ctx, e)
		}),
		func() error { return k.NextException.Set(ctx, g.NextExceptionId) },
		func() error { return k.Operations.Import(ctx, g.Operations) },
		each(g.OpenFundings, func(f types.OpenFunding) error {
			return k.OpenFundings.Set(ctx, collections.Join(f.Reservation, f.IntentId))
		}),
	)
}

// collect appends what make returns for every record of m, in key order.
func collect[K, V, T any](ctx sdk.Context, m collections.Map[K, V], into *[]T, make func(K, V) (T, error)) func() error {
	return func() error {
		return m.Walk(ctx, nil, func(key K, value V) (bool, error) {
			t, err := make(key, value)
			*into = append(*into, t)
			return err != nil, err
		})
	}
}

func same[K, V any](_ K, v V) (V, error) { return v, nil }

// ExportGenesis returns the whole state, in key order.
func (k *Keeper) ExportGenesis(ctx sdk.Context) (*types.GenesisState, error) {
	g := &types.GenesisState{}
	return g, inOrder(
		func() (err error) { g.Params, err = k.Params.Get(ctx); return err },
		collect(ctx, k.Obligations, &g.Obligations, func(_ pairKey, o types.Obligation) (types.Obligation, error) {
			terms, err := k.Terms.Get(ctx, o.Id)
			o.Terms = terms
			return o, err
		}),
		collect(ctx, k.Paid, &g.TierPayments, func(key collections.Pair[string, uint32], paid sdkmath.Int) (types.TierPayment, error) {
			return types.TierPayment{Obligation: key.K1(), Tier: key.K2(), Paid: paid}, nil
		}),
		collect(ctx, k.Entries, &g.Entries, same),
		collect(ctx, k.SourceUses, &g.SourceUses, func(id string, u types.SourceUse) (types.SourceUse, error) {
			it, err := k.Allocations.Iterate(ctx, collections.NewPrefixedTripleRange[string, string, uint64](id))
			if err == nil {
				u.Allocations, err = it.Values()
			}
			return u, err
		}),
		collect(ctx, k.Sweeps, &g.Sweeps, same),
		collect(ctx, k.Transfers, &g.Transfers, same),
		collect(ctx, k.Exceptions, &g.Exceptions, same),
		func() (err error) { g.NextExceptionId, err = k.NextException.Peek(ctx); return err },
		func() (err error) { g.Operations, err = k.Operations.Export(ctx); return err },
		func() error {
			return k.OpenFundings.Walk(ctx, nil, func(key pairKey) (bool, error) {
				g.OpenFundings = append(g.OpenFundings, types.OpenFunding{Reservation: key.K1(), IntentId: key.K2()})
				return false, nil
			})
		},
	)
}
