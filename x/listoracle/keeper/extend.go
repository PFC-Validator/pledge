package keeper

import (
	"bytes"
	"errors"
	"slices"
	"sync"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/listoracle/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/voteext/observe"
	voteext "github.com/terra-money/core/v2/x/voteext/types"
)

// Slot returns the module's part of the vote extension.
func (k *Keeper) Slot() voteext.Slot { return slot{k} }

type slot struct{ k *Keeper }

func (slot) Info() voteext.SlotInfo {
	return voteext.SlotInfo{Slot: voteext.SlotWallets, Name: types.ModuleName, Version: types.SlotVersion, MaxBytes: types.MaxSlotBytes}
}

// changesEvery is how often a long list of differences is reported one by one
// instead of as a batch. Validators that disagree about a few wallets never
// agree on a batch, and this way the others are stored all the same.
const changesEvery = 4

// Extend compares each source's last complete publication with the stored list
// and reports the differences, or the hash of all of them when they are many.
// Validators that read the same publication report the same. When there are no
// differences it confirms the stored list.
func (s slot) Extend(ctx sdk.Context) ([]byte, error) {
	if s.k.observations == nil {
		return nil, nil
	}
	params, err := s.k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	sources, err := s.k.sources(ctx)
	if err != nil {
		return nil, err
	}
	latest := s.k.observations.Latest()
	var out types.WalletSlot
	var changed []int
	var changes [][]types.Change
	for _, src := range sources {
		i := slices.IndexFunc(latest.Lists, func(l observe.List) bool { return l.Source == src.Id })
		if i < 0 || !src.ActiveAt(ctx.BlockHeight()) {
			continue
		}
		r, err := s.k.report(ctx, params, src, &latest.Lists[i])
		if err != nil {
			ctx.Logger().Info("abstaining from a wallet list", "source", src.Id, "err", err)
			continue
		}
		if r == nil {
			continue
		}
		// Every report fits without its changes, and even then it says whether
		// the stored list is up to date. That goes first.
		if len(r.Changes) > 0 {
			changed, changes = append(changed, len(out.Reports)), append(changes, r.Changes)
			r.Changes = nil
		}
		out.Reports = append(out.Reports, *r)
	}
	if len(out.Reports) == 0 {
		return nil, nil
	}
	// Let the sources take turns at the front, so that one long list cannot
	// hold up the others. The blocks for long lists have turns of their own.
	turn := ctx.BlockHeight() / changesEvery
	if ctx.BlockHeight()%changesEvery != 0 {
		turn = ctx.BlockHeight() - turn
	}
	for i := range changed {
		next := (i + int(turn%int64(len(changed)))) % len(changed)
		fill(&out, changed[next], changes[next])
	}
	return out.Marshal()
}

// fill adds as many of the changes to a report as fit.
func fill(out *types.WalletSlot, report int, changes []types.Change) {
	r := &out.Reports[report]
	for i := range changes {
		r.Changes = changes[:i+1]
		if out.Size() > types.MaxSlotBytes {
			r.Changes = changes[:i]
			return
		}
	}
}

// report says what one source's publication means for the stored list. It
// returns nil when there is nothing to say now.
func (k *Keeper) report(ctx sdk.Context, params types.Params, s types.Source, l *observe.List) (*types.SourceReport, error) {
	now := ctx.BlockTime().Unix()
	switch {
	case l.Parser != s.Parser:
		return nil, errorsmod.Wrapf(pledgeway.ErrState, "the reader is %s and the source needs %s", l.Parser, s.Parser)
	case l.Simulated && !s.Simulated:
		// Fixture data must never reach a source that is taken for real.
		return nil, errorsmod.Wrap(pledgeway.ErrState, "the list is simulated and the source is not")
	case now-l.ReadAt >= int64(s.MaxReadAgeSeconds), l.ReadAt-now >= int64(s.MaxReadAgeSeconds):
		return nil, errorsmod.Wrap(pledgeway.ErrExpired, "the publisher was not read recently")
	}
	checkpoint, err := k.checkpoint(ctx, s.Id, ctx.BlockHeight())
	if err != nil {
		return nil, err
	}
	order := types.ComparePublications(s.Version, l.Publication, checkpoint.Version, checkpoint.Publication)
	if order < 0 {
		return nil, errorsmod.Wrapf(errBehind, "publication %d is older than the confirmed %d", l.Publication, checkpoint.Publication)
	}
	index, err := k.index(ctx, s.Id)
	if err != nil {
		return nil, err
	}
	r := &types.SourceReport{Source: s.Id, Version: s.Version, Publication: l.Publication, Evidence: l.Digest}
	d := k.differences.get(s, l, index.Index, params.MaxListed, func() ([]types.Change, error) { return k.compare(ctx, params, s, l) })
	switch {
	case errors.Is(d.err, errBehind):
		return nil, d.err
	case d.err == nil && len(d.changes) == 0:
		confirmed := order == 0 && !checkpoint.Updating && checkpoint.Index == index.Index
		// Renew well before the limits, so that a few failed votes do no harm.
		if confirmed && ctx.BlockHeight()-checkpoint.SignedHeight < max(1, int64(s.StaleAfterBlocks)/4) && now-checkpoint.ConfirmedAt < s.StaleSeconds()/4 {
			return nil, nil
		}
		r.Complete, r.ConfirmedIndex = true, index.Index
		return r, nil
	case d.err != nil || order == 0:
		// The stored list is not what the publisher says now, and the state
		// cannot take the difference. Say that much.
		ctx.Logger().Error("cannot store a wallet list", "source", s.Id, "publication", l.Publication, "err", d.err)
		return r, nil
	}
	load, ok, err := k.load(ctx, s.Id)
	switch {
	case err != nil:
		return nil, err
	case ok && load.Publication == l.Publication && bytes.Equal(load.Next, d.hash):
		// Proposers are bringing exactly these differences.
		return nil, nil
	case len(d.changes) > int(params.MaxChanges) && ctx.BlockHeight()%changesEvery != 0:
		r.Batch = &types.Batch{Index: index.Index, Changes: uint32(len(d.changes)), Hash: d.hash}
	default:
		r.Changes = d.changes[:min(len(d.changes), int(params.MaxChanges))]
	}
	return r, nil
}

// errBehind marks a publication that is older than what the state has.
var errBehind = errors.New("the reader is behind")

// newer checks that a publication may change a membership.
func newer(s types.Source, l *observe.List, m types.Membership) error {
	switch order := types.ComparePublications(s.Version, l.Publication, m.Version, m.Publication); {
	case order < 0:
		return errorsmod.Wrapf(errBehind, "record %s was set by the newer publication %d", m.Record, m.Publication)
	case order == 0:
		return errorsmod.Wrapf(pledgeway.ErrConflict, "record %s was set to something else by the same publication", m.Record)
	}
	return nil
}

// compare returns every difference between a publication and the stored list,
// in the order in which they are reported.
func (k *Keeper) compare(ctx sdk.Context, params types.Params, s types.Source, l *observe.List) ([]types.Change, error) {
	type key struct{ wallet, record string }
	stored := map[key]types.Membership{}
	err := k.walkCurrent(ctx, collections.NewPrefixedQuadRange[string, string, string, int64](s.Id), ctx.BlockHeight(), func(m types.Membership) {
		stored[key{types.WalletKey(m.Network, m.Address), m.Record}] = m
	})
	if err != nil {
		return nil, err
	}
	var changes []types.Change
	listed := uint32(0)
	for _, r := range l.Records {
		if !s.Covers(r.Network) {
			continue
		}
		listed++
		c := types.Change{Network: r.Network, Address: r.Address, Record: r.ID, Category: r.Category, Operation: types.Operation_OPERATION_ADD}
		if err := c.Validate(); err != nil {
			return nil, err
		}
		at := key{types.WalletKey(r.Network, r.Address), r.ID}
		if m := stored[at]; !m.Same(c) {
			if err := newer(s, l, m); err != nil {
				return nil, err
			}
			changes = append(changes, c)
		}
		delete(stored, at)
	}
	if listed > params.MaxListed {
		return nil, errorsmod.Wrapf(pledgeway.ErrLimit, "the source lists %d wallets, over %d", listed, params.MaxListed)
	}
	for _, m := range stored {
		if !m.Listed {
			continue
		}
		if err := newer(s, l, m); err != nil {
			return nil, err
		}
		changes = append(changes, types.Change{Network: m.Network, Address: m.Address, Record: m.Record, Operation: types.Operation_OPERATION_REMOVE})
	}
	slices.SortFunc(changes, types.CompareChanges)
	return changes, nil
}

// differences remembers the last comparison for each source, because walking a
// list for every block would be slow. Only Extend and Carry use it, so it
// cannot affect the state.
type differences struct {
	mu   sync.Mutex
	last map[string]difference
}

type difference struct {
	version, publication, index uint64
	maxListed                   uint32
	digest                      []byte

	changes []types.Change
	// chunks and hash are the changes as a batch.
	chunks []types.Chunk
	hash   []byte
	err    error
}

func (d *differences) get(s types.Source, l *observe.List, index uint64, maxListed uint32, compare func() ([]types.Change, error)) difference {
	d.mu.Lock()
	defer d.mu.Unlock()
	last, ok := d.last[s.Id]
	if ok && last.version == s.Version && last.publication == l.Publication && last.index == index && last.maxListed == maxListed && bytes.Equal(last.digest, l.Digest) {
		return last
	}
	next := difference{version: s.Version, publication: l.Publication, index: index, maxListed: maxListed, digest: l.Digest}
	if next.changes, next.err = compare(); next.err == nil {
		next.chunks, next.hash, next.err = types.Chunks(next.changes)
	}
	if d.last == nil {
		d.last = map[string]difference{}
	}
	d.last[s.Id] = next
	return next
}
