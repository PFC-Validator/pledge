package keeper

import (
	"bytes"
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

// agreed is one statement and the power of the validators that made it. The
// report has at most the one change that the statement is about.
type agreed struct {
	report types.SourceReport
	power  int64
}

// kind orders the statements about one source.
func (a agreed) kind() int {
	switch {
	case a.report.Complete:
		return 0
	case a.report.Batch != nil:
		return 1
	}
	return 2
}

// Apply accepts each statement that more than two thirds of the voting power
// made in the same words. Every change is counted by itself, so disagreement
// about one wallet does not hold up another.
//
// It also ends the completeness of a list as soon as more than two thirds say
// that it is out of date, even if they do not agree on what is missing. When
// the block hides so many votes that this may be so, the list does not count in
// this block, and the next proposer can show the votes again.
func (s slot) Apply(ctx sdk.Context, votes voteext.Votes) error {
	sources, err := s.k.sources(ctx)
	if err != nil {
		return err
	}
	outdated := make([]int64, len(sources))
	counted := map[string]*agreed{}
	count := func(r types.SourceReport, power int64) error {
		key, err := r.Marshal()
		if err != nil {
			return err
		}
		a, ok := counted[string(key)]
		if !ok {
			a = &agreed{report: r}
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
			i := slices.IndexFunc(sources, func(src types.Source) bool {
				return src.Id == r.Source && src.Version == r.Version && src.ActiveAt(votes.Height)
			})
			if i < 0 {
				continue
			}
			if !r.Complete {
				outdated[i] += v.Power
			}
			if r.Complete || r.Batch != nil {
				if err := count(r, v.Power); err != nil {
					return err
				}
			}
			for _, c := range r.Changes {
				one := r
				one.Changes = []types.Change{c}
				if err := count(one, v.Power); err != nil {
					return err
				}
			}
		}
	}
	for i, src := range sources {
		if votes.Quorum(outdated[i]) {
			if err := s.k.markUpdating(ctx, src.Id); err != nil {
				return err
			}
		} else if votes.Possible(outdated[i]) {
			if err := s.k.Held.Set(ctx, src.Id, ctx.BlockHeight()); err != nil {
				return err
			}
			ctx.EventManager().EmitEvent(newEvent("WalletSourceHeld", src.Id,
				number("signed_height", votes.Height), number("unseen_power", votes.Unseen), number("total_power", votes.TotalPower)))
		}
	}
	var accepted []agreed
	for _, a := range counted {
		if votes.Quorum(a.power) {
			accepted = append(accepted, *a)
		}
	}
	// At most one statement about a membership, one batch of a source and one
	// confirmation of it can have two thirds. That makes the order total.
	slices.SortFunc(accepted, func(a, b agreed) int {
		if order := cmp.Or(strings.Compare(a.report.Source, b.report.Source), cmp.Compare(a.kind(), b.kind())); order != 0 || a.kind() < 2 {
			return order
		}
		return types.CompareChanges(a.report.Changes[0], b.report.Changes[0])
	})
	for _, a := range accepted {
		switch a.kind() {
		case 0:
			err = s.k.confirm(ctx, votes, a)
		case 1:
			err = s.k.agree(ctx, votes, a)
		default:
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

// markUpdating ends the completeness of a source's list until its next
// confirmation.
func (k *Keeper) markUpdating(ctx sdk.Context, source string) error {
	c, err := k.checkpoint(ctx, source, ctx.BlockHeight())
	if err != nil || c.AppliedHeight == 0 || c.Updating {
		return err
	}
	c.Updating, c.AppliedHeight = true, ctx.BlockHeight()
	if err := k.setCheckpoint(ctx, c); err != nil {
		return err
	}
	ctx.EventManager().EmitEvent(newEvent("WalletSourceOutdated", source,
		number("source_version", c.Version), number("last_publication", c.Publication), number("index", c.Index)))
	return nil
}

// update stores changes of one publication. It keeps what they have in common.
type update struct {
	k          *Keeper
	source     types.Source
	index      types.SourceIndex
	checkpoint types.Checkpoint
	// common has the publication and the votes.
	common    types.Membership
	maxListed uint64
}

func (k *Keeper) newUpdate(ctx sdk.Context, common types.Membership) (*update, error) {
	u := &update{k: k, common: common}
	params, err := k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	u.maxListed = uint64(params.MaxListed)
	if u.source, err = k.source(ctx, common.Source); err != nil {
		return nil, err
	}
	if u.index, err = k.index(ctx, common.Source); err != nil {
		return nil, err
	}
	u.checkpoint, err = k.checkpoint(ctx, common.Source, ctx.BlockHeight())
	return u, err
}

// set stores one change. A change that the state already has does nothing.
func (u *update) set(ctx sdk.Context, c types.Change) error {
	m := u.common
	var last types.Membership
	wallet := types.WalletKey(c.Network, c.Address)
	err := u.k.walkCurrent(ctx, collections.NewSuperPrefixedQuadRange3[string, string, string, int64](m.Source, wallet, c.Record), ctx.BlockHeight(),
		func(m types.Membership) { last = m })
	if err != nil {
		return err
	}
	if last.Same(c) {
		return nil
	}
	if types.ComparePublications(m.Version, m.Publication, last.Version, last.Publication) <= 0 ||
		types.ComparePublications(m.Version, m.Publication, u.checkpoint.Version, u.checkpoint.Publication) <= 0 {
		return notApplied("publication %d is not newer than what is stored for record %s", m.Publication, c.Record)
	}
	add := c.Operation == types.Operation_OPERATION_ADD
	switch {
	case last.AppliedHeight == ctx.BlockHeight():
		// The history has room for one change in a block.
		return notApplied("record %s already changed in this block", c.Record)
	case add && !u.source.Covers(c.Network):
		return notApplied("source %s does not cover network %s", m.Source, c.Network)
	case add && !last.Listed && u.index.Listed >= u.maxListed:
		return notApplied("source %s already lists %d wallets", m.Source, u.index.Listed)
	case add && !last.Listed:
		u.index.Listed++
	case !add:
		u.index.Listed--
	}
	u.index.Index++
	m.Network, m.Address, m.Record, m.Category = c.Network, c.Address, c.Record, c.Category
	m.Listed, m.AppliedHeight = add, ctx.BlockHeight()
	if err := u.k.Memberships.Set(ctx, collections.Join4(m.Source, wallet, m.Record, m.AppliedHeight), m); err != nil {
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
		number("index", u.index.Index), number("signed_height", m.SignedHeight),
		number("power", m.Power), number("total_power", m.TotalPower)))
	return nil
}

// change applies one difference. Validators sign a difference again until they
// see it in the state, so an exact repeat is normal and has no effect.
func (k *Keeper) change(ctx sdk.Context, votes voteext.Votes, a agreed) error {
	r, c := a.report, a.report.Changes[0]
	digest, err := types.VoteFor(ctx.ChainID(), votes.Height, r, c).Digest()
	if err != nil {
		return err
	}
	u, err := k.newUpdate(ctx, types.Membership{
		Source: r.Source, Version: r.Version, Publication: r.Publication, Evidence: r.Evidence, VoteDigest: digest,
		SignedHeight: votes.Height, Power: a.power, TotalPower: votes.TotalPower,
	})
	if err != nil {
		return err
	}
	before := u.index.Index
	if err := u.set(ctx, c); err != nil || u.index.Index == before {
		return err
	}
	// Validators would have abstained if a batch had this change to come.
	if err := k.Loads.Remove(ctx, r.Source); err != nil {
		return err
	}
	return k.Indexes.Set(ctx, r.Source, u.index)
}

// agree records the hash of a batch, so that proposers can bring its chunks.
// It replaces a batch that was not finished: its proposers may all be gone, or
// there is a newer publication.
func (k *Keeper) agree(ctx sdk.Context, votes voteext.Votes, a agreed) error {
	r := a.report
	index, err := k.index(ctx, r.Source)
	if err != nil {
		return err
	}
	if index.Index != r.Batch.Index {
		return notApplied("the stored list is at %d and validators compared %d", index.Index, r.Batch.Index)
	}
	last, err := k.checkpoint(ctx, r.Source, ctx.BlockHeight())
	if err != nil {
		return err
	}
	if types.ComparePublications(r.Version, r.Publication, last.Version, last.Publication) <= 0 {
		return notApplied("publication %d is not newer than the confirmed %d", r.Publication, last.Publication)
	}
	old, _, err := k.load(ctx, r.Source)
	if err != nil || bytes.Equal(old.Next, r.Batch.Hash) {
		return err
	}
	l := types.Load{
		Source: r.Source, Version: r.Version, Publication: r.Publication, Evidence: r.Evidence,
		Hash: r.Batch.Hash, Next: r.Batch.Hash, Remaining: r.Batch.Changes,
		SignedHeight: votes.Height, Power: a.power, TotalPower: votes.TotalPower,
	}
	if err := k.Loads.Set(ctx, l.Source, l); err != nil {
		return err
	}
	ctx.EventManager().EmitEvent(newEvent("WalletBatchAgreed", l.Source,
		number("source_version", l.Version), number("publication", l.Publication), sdk.NewAttribute("evidence", hex.EncodeToString(l.Evidence)),
		sdk.NewAttribute("batch", hex.EncodeToString(l.Hash)), number("changes", uint64(l.Remaining)), number("signed_height", l.SignedHeight),
		number("power", l.Power), number("total_power", l.TotalPower)))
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
	if types.ComparePublications(r.Version, r.Publication, last.Version, last.Publication) < 0 {
		return notApplied("publication %d is older than the confirmed %d", r.Publication, last.Publication)
	}
	c := types.Checkpoint{
		Source: r.Source, Version: r.Version, Publication: r.Publication, Evidence: r.Evidence, Index: index.Index, Listed: index.Listed,
		SignedHeight: votes.Height, AppliedHeight: ctx.BlockHeight(), Power: a.power, TotalPower: votes.TotalPower,
		// After a halt the validators may still have signed by what they read
		// before it, so the time of this block would be too late.
		ConfirmedAt: votes.SignedTime,
	}
	if c.ConfirmedAt == 0 {
		// Only at the first height with extensions, so this block's time is the
		// nearest that is known.
		c.ConfirmedAt = ctx.BlockTime().Unix()
	}
	// A batch that is left over belongs to a publication that was withdrawn.
	if err := k.Loads.Remove(ctx, c.Source); err != nil {
		return err
	}
	if err := k.setCheckpoint(ctx, c); err != nil {
		return err
	}
	ctx.EventManager().EmitEvent(newEvent("WalletSourceConfirmed", c.Source,
		number("source_version", c.Version), number("publication", c.Publication), sdk.NewAttribute("evidence", hex.EncodeToString(c.Evidence)),
		number("index", c.Index), number("listed", c.Listed), number("signed_height", c.SignedHeight),
		number("power", c.Power), number("total_power", c.TotalPower)))
	return nil
}

// setCheckpoint stores one and removes at most two that are past the retention.
func (k *Keeper) setCheckpoint(ctx sdk.Context, next types.Checkpoint) error {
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
	return k.Checkpoints.Set(ctx, collections.Join(next.Source, next.AppliedHeight), next)
}
