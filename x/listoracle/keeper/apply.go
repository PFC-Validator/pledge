package keeper

import (
	"cmp"
	"encoding/hex"
	"errors"
	"slices"
	"strings"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/listoracle/types"
	voteext "github.com/terra-money/core/v2/x/voteext/types"
)

// agreed is one statement and the power of the validators that made it. A
// statement is a confirmation when it has no change.
type agreed struct {
	report types.SourceReport
	change *types.Change
	power  int64
}

// Apply accepts each statement that more than two thirds of the voting power
// made in the same words. Every change is counted by itself, so disagreement
// about one wallet does not hold up another.
func (s slot) Apply(ctx sdk.Context, votes voteext.Votes) error {
	sources, err := s.k.sources(ctx)
	if err != nil {
		return err
	}
	counted := map[string]*agreed{}
	count := func(r types.SourceReport, c *types.Change, power int64) error {
		r.Changes = nil
		if c != nil {
			r.Changes = []types.Change{*c}
		}
		key, err := r.Marshal()
		if err != nil {
			return err
		}
		a, ok := counted[string(key)]
		if !ok {
			a = &agreed{report: r, change: c}
			counted[string(key)] = a
		}
		a.power += power
		return nil
	}
	for _, v := range votes.Votes {
		// A validator cannot vote twice on one membership, because a slot with
		// a repeated source or change does not decode.
		reports, err := types.DecodeSlot(v.Data)
		if err != nil {
			ctx.Logger().Info("ignoring a wallet slot", "validator", sdk.ConsAddress(v.Validator).String(), "err", err)
			continue
		}
		for _, r := range reports {
			if !slices.ContainsFunc(sources, func(src types.Source) bool {
				return src.Id == r.Source && src.Version == r.Version && src.ActiveAt(votes.Height)
			}) {
				continue
			}
			if r.Complete {
				if err := count(r, nil, v.Power); err != nil {
					return err
				}
			}
			for i := range r.Changes {
				if err := count(r, &r.Changes[i], v.Power); err != nil {
					return err
				}
			}
		}
	}
	var accepted []agreed
	for _, a := range counted {
		if votes.Quorum(a.power) {
			accepted = append(accepted, *a)
		}
	}
	// At most one statement about a membership, and at most one confirmation
	// of a source, can have two thirds. That makes the order total.
	slices.SortFunc(accepted, func(a, b agreed) int {
		if order := cmp.Or(strings.Compare(a.report.Source, b.report.Source), cmp.Compare(len(a.report.Changes), len(b.report.Changes))); order != 0 || a.change == nil {
			return order
		}
		return types.CompareChanges(*a.change, *b.change)
	})
	for _, a := range accepted {
		if a.change == nil {
			err = s.k.confirm(ctx, votes, a)
		} else {
			err = s.k.change(ctx, votes, a)
		}
		if errors.Is(err, errNotApplied) {
			ctx.Logger().Info("an agreed wallet statement does not apply", "source", a.report.Source, "publication", a.report.Publication, "err", err)
		} else if err != nil {
			return err
		}
	}
	return nil
}

// errNotApplied marks a statement that is too old or does not fit the state.
var errNotApplied = errors.New("not applied")

func notApplied(format string, args ...any) error {
	return errorsmod.Wrapf(errNotApplied, format, args...)
}

// change applies one difference. Validators sign a difference again until they
// see it in the state, so an exact repeat is normal and has no effect.
func (k *Keeper) change(ctx sdk.Context, votes voteext.Votes, a agreed) error {
	r, c := a.report, *a.change
	source, err := k.source(ctx, r.Source)
	if err != nil {
		return err
	}
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	var last types.Membership
	wallet := types.WalletKey(c.Network, c.Address)
	err = k.walkCurrent(ctx, collections.NewSuperPrefixedQuadRange3[string, string, string, int64](r.Source, wallet, c.Record), ctx.BlockHeight(),
		func(m types.Membership) { last = m })
	if err != nil {
		return err
	}
	if last.Same(c) {
		return nil
	}
	checkpoint, err := k.checkpoint(ctx, r.Source, ctx.BlockHeight())
	if err != nil {
		return err
	}
	if !types.Newer(r.Version, r.Publication, last.Version, last.Publication) ||
		!types.Newer(r.Version, r.Publication, checkpoint.Version, checkpoint.Publication) {
		return notApplied("publication %d is not newer than what is stored for record %s", r.Publication, c.Record)
	}
	index, err := k.index(ctx, r.Source)
	if err != nil {
		return err
	}
	add := c.Operation == types.Operation_OPERATION_ADD
	switch {
	case add && !source.Covers(c.Network):
		return notApplied("source %s does not cover network %s", r.Source, c.Network)
	case add && !last.Listed && index.Listed >= uint64(params.MaxListed):
		return notApplied("source %s already lists %d wallets", r.Source, index.Listed)
	case add && !last.Listed:
		index.Listed++
	case !add:
		index.Listed--
	}
	index.Index++
	digest, err := types.VoteFor(ctx.ChainID(), votes.Height, r, c).Digest()
	if err != nil {
		return err
	}
	m := types.Membership{
		Source: r.Source, Network: c.Network, Address: c.Address, Record: c.Record, Category: c.Category, Listed: add,
		Version: r.Version, Publication: r.Publication, Evidence: r.Evidence, VoteDigest: digest,
		SignedHeight: votes.Height, AppliedHeight: ctx.BlockHeight(), Power: a.power, TotalPower: votes.TotalPower,
	}
	if err := k.Memberships.Set(ctx, collections.Join4(m.Source, wallet, m.Record, m.AppliedHeight), m); err != nil {
		return err
	}
	if err := k.Indexes.Set(ctx, m.Source, index); err != nil {
		return err
	}
	operation := "remove"
	if add {
		operation = "add"
	}
	ctx.EventManager().EmitEvent(newEvent("WalletMembershipChanged", m.Source,
		sdk.NewAttribute("network", m.Network), sdk.NewAttribute("address", hex.EncodeToString(m.Address)),
		sdk.NewAttribute("record", m.Record), sdk.NewAttribute("category", m.Category), sdk.NewAttribute("operation", operation),
		number("publication", m.Publication), sdk.NewAttribute("evidence", hex.EncodeToString(m.Evidence)),
		number("index", index.Index), number("signed_height", m.SignedHeight),
		number("power", m.Power), number("total_power", m.TotalPower)))
	return nil
}

// confirm records that the stored list equals a complete publication.
func (k *Keeper) confirm(ctx sdk.Context, votes voteext.Votes, a agreed) error {
	r := a.report
	index, err := k.index(ctx, r.Source)
	if err != nil {
		return err
	}
	if index.Index != r.ConfirmedIndex {
		return notApplied("the stored list is at %d and validators compared %d", index.Index, r.ConfirmedIndex)
	}
	last, err := k.checkpoint(ctx, r.Source, ctx.BlockHeight())
	if err != nil {
		return err
	}
	if r.Publication < last.Publication {
		return notApplied("publication %d is older than the confirmed %d", r.Publication, last.Publication)
	}
	c := types.Checkpoint{
		Source: r.Source, Version: r.Version, Publication: r.Publication, Evidence: r.Evidence, Index: index.Index, Listed: index.Listed,
		SignedHeight: votes.Height, AppliedHeight: ctx.BlockHeight(), Power: a.power, TotalPower: votes.TotalPower,
	}
	if err := k.pruneCheckpoints(ctx, c); err != nil {
		return err
	}
	if err := k.Checkpoints.Set(ctx, collections.Join(c.Source, c.AppliedHeight), c); err != nil {
		return err
	}
	ctx.EventManager().EmitEvent(newEvent("WalletSourceConfirmed", c.Source,
		number("source_version", c.Version), number("publication", c.Publication), sdk.NewAttribute("evidence", hex.EncodeToString(c.Evidence)),
		number("index", c.Index), number("listed", c.Listed), number("signed_height", c.SignedHeight),
		number("power", c.Power), number("total_power", c.TotalPower)))
	return nil
}

// pruneCheckpoints removes at most two that are past the retention.
func (k *Keeper) pruneCheckpoints(ctx sdk.Context, next types.Checkpoint) error {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	var old []collections.Pair[string, int64]
	err = k.Checkpoints.Walk(ctx, collections.NewPrefixedPairRange[string, int64](next.Source).EndExclusive(next.AppliedHeight-int64(params.HistoryBlocks)),
		func(key collections.Pair[string, int64], _ types.Checkpoint) (bool, error) {
			old = append(old, key)
			return len(old) == 2, nil
		})
	if err != nil {
		return err
	}
	for _, key := range old {
		if err := k.Checkpoints.Remove(ctx, key); err != nil {
			return err
		}
	}
	return nil
}
