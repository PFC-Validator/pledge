package keeper

import (
	"bytes"
	"slices"
	"strings"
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

// Extend compares each source's last complete publication with the stored list
// and reports the first differences. Validators that read the same publication
// report the same ones. When there are none it confirms the stored list.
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
	var changed []types.SourceReport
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
		if r.Complete {
			// These are small and keep the lists fresh, so they go first.
			out.Reports = append(out.Reports, r)
		} else if len(r.Changes) > 0 {
			changed = append(changed, r)
		}
	}
	// Let the sources take turns at the front, so that one long list cannot
	// hold up the others.
	for i := range changed {
		r := changed[(i+int(ctx.BlockHeight()%int64(len(changed))))%len(changed)]
		fill(&out, r)
	}
	if len(out.Reports) == 0 {
		return nil, nil
	}
	slices.SortFunc(out.Reports, func(a, b types.SourceReport) int { return strings.Compare(a.Source, b.Source) })
	return out.Marshal()
}

// fill adds as many of the changes as fit.
func fill(out *types.WalletSlot, r types.SourceReport) {
	changes := r.Changes
	r.Changes = nil
	out.Reports = append(out.Reports, r)
	last := &out.Reports[len(out.Reports)-1]
	for _, c := range changes {
		last.Changes = append(last.Changes, c)
		if out.Size() > types.MaxSlotBytes {
			last.Changes = last.Changes[:len(last.Changes)-1]
			break
		}
	}
	if len(last.Changes) == 0 {
		out.Reports = out.Reports[:len(out.Reports)-1]
	}
}

// report says what one source's publication means for the stored list. The
// zero report means that there is nothing to say now.
func (k *Keeper) report(ctx sdk.Context, params types.Params, s types.Source, l *observe.List) (types.SourceReport, error) {
	none := types.SourceReport{}
	now := ctx.BlockTime().Unix()
	switch {
	case l.Parser != s.Parser:
		return none, errorsmod.Wrapf(pledgeway.ErrState, "the reader is %s and the source needs %s", l.Parser, s.Parser)
	case l.Simulated && !s.Simulated:
		// Fixture data must never reach a source that is taken for real.
		return none, errorsmod.Wrap(pledgeway.ErrState, "the list is simulated and the source is not")
	case now-l.ReadAt >= int64(s.MaxReadAgeSeconds), l.ReadAt-now >= int64(s.MaxReadAgeSeconds):
		return none, errorsmod.Wrap(pledgeway.ErrExpired, "the publisher was not read recently")
	}
	checkpoint, err := k.checkpoint(ctx, s.Id, ctx.BlockHeight())
	if err != nil {
		return none, err
	}
	if l.Publication < checkpoint.Publication {
		return none, errorsmod.Wrapf(pledgeway.ErrState, "publication %d is older than the confirmed %d", l.Publication, checkpoint.Publication)
	}
	index, err := k.index(ctx, s.Id)
	if err != nil {
		return none, err
	}
	changes, err := k.differences.get(s, l, index.Index, params.MaxListed, func() ([]types.Change, error) { return k.compare(ctx, params, s, l) })
	if err != nil {
		return none, err
	}
	r := types.SourceReport{Source: s.Id, Version: s.Version, Publication: l.Publication, Evidence: l.Digest}
	if len(changes) == 0 {
		confirmed := checkpoint.Version == s.Version && checkpoint.Publication == l.Publication && checkpoint.Index == index.Index
		// Renew well before the limit, so that a few failed votes do no harm.
		if confirmed && ctx.BlockHeight()-checkpoint.SignedHeight < max(1, int64(s.StaleAfterBlocks)/4) {
			return none, nil
		}
		r.Complete, r.ConfirmedIndex = true, index.Index
		return r, nil
	}
	if !types.Newer(s.Version, l.Publication, checkpoint.Version, checkpoint.Publication) {
		return none, errorsmod.Wrapf(pledgeway.ErrConflict, "publication %d differs from what was confirmed for it", l.Publication)
	}
	r.Changes = changes[:min(len(changes), int(params.MaxChanges))]
	return r, nil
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
			if !types.Newer(s.Version, l.Publication, m.Version, m.Publication) {
				return nil, errorsmod.Wrapf(pledgeway.ErrConflict, "record %s was already set by publication %d", r.ID, m.Publication)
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
		if !types.Newer(s.Version, l.Publication, m.Version, m.Publication) {
			return nil, errorsmod.Wrapf(pledgeway.ErrConflict, "record %s was already set by publication %d", m.Record, m.Publication)
		}
		changes = append(changes, types.Change{Network: m.Network, Address: m.Address, Record: m.Record, Operation: types.Operation_OPERATION_REMOVE})
	}
	slices.SortFunc(changes, types.CompareChanges)
	return changes, nil
}

// differences remembers the last comparison for each source, because walking a
// list for every block would be slow. Only Extend uses it, so it cannot affect
// the state.
type differences struct {
	mu   sync.Mutex
	last map[string]difference
}

type difference struct {
	version, publication, index uint64
	maxListed                   uint32
	digest                      []byte
	changes                     []types.Change
	err                         error
}

func (d *differences) get(s types.Source, l *observe.List, index uint64, maxListed uint32, compare func() ([]types.Change, error)) ([]types.Change, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	last, ok := d.last[s.Id]
	if ok && last.version == s.Version && last.publication == l.Publication && last.index == index && last.maxListed == maxListed && bytes.Equal(last.digest, l.Digest) {
		return last.changes, last.err
	}
	changes, err := compare()
	if d.last == nil {
		d.last = map[string]difference{}
	}
	d.last[s.Id] = difference{s.Version, l.Publication, index, maxListed, l.Digest, changes, err}
	return changes, err
}
