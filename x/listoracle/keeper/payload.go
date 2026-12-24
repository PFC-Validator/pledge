package keeper

import (
	"bytes"
	"encoding/hex"
	"errors"
	"slices"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/listoracle/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/voteext/observe"
	voteext "github.com/terra-money/core/v2/x/voteext/types"
)

var _ voteext.Carrier = slot{}

// Carry brings the next chunks of the agreed batches that this proposer has.
func (s slot) Carry(ctx sdk.Context, limit int) ([]byte, error) {
	if s.k.observations == nil {
		return nil, nil
	}
	params, err := s.k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	loads, err := values(ctx, s.k.Loads)
	if err != nil {
		return nil, err
	}
	latest := s.k.observations.Latest()
	var out types.Payload
	room := types.MaxPayloadChanges
	for _, load := range loads {
		i := slices.IndexFunc(latest.Lists, func(l observe.List) bool { return l.Source == load.Source && l.Publication == load.Publication })
		if i < 0 {
			continue
		}
		source, err := s.k.source(ctx, load.Source)
		if err != nil {
			return nil, err
		}
		index, err := s.k.index(ctx, load.Source)
		if err != nil {
			return nil, err
		}
		l := &latest.Lists[i]
		d := s.k.differences.get(source, l, index.Index, params.MaxListed, func() ([]types.Change, error) { return s.k.compare(ctx, params, source, l) })
		if d.err != nil || !bytes.Equal(d.hash, load.Next) {
			ctx.Logger().Info("this node does not have the agreed batch", "source", load.Source, "publication", load.Publication, "err", d.err)
			continue
		}
		out.Sources = append(out.Sources, types.SourceChunks{Source: load.Source})
		last := &out.Sources[len(out.Sources)-1]
		for _, c := range d.chunks {
			last.Chunks = append(last.Chunks, c)
			if len(c.Changes) > room || out.Size() > limit {
				last.Chunks = last.Chunks[:len(last.Chunks)-1]
				break
			}
			room -= len(c.Changes)
		}
		if len(last.Chunks) == 0 {
			out.Sources = out.Sources[:len(out.Sources)-1]
			break
		}
	}
	if len(out.Sources) == 0 {
		return nil, nil
	}
	return out.Marshal()
}

// CheckPayload accepts only the next chunks of agreed batches.
func (s slot) CheckPayload(ctx sdk.Context, data []byte) error {
	sources, err := types.DecodePayload(data)
	if err != nil {
		return err
	}
	for _, c := range sources {
		if _, _, err := s.k.follow(ctx, c); err != nil {
			return err
		}
	}
	return nil
}

// follow returns a source's load as it is before and after the chunks.
func (k *Keeper) follow(ctx sdk.Context, c types.SourceChunks) (before, after types.Load, err error) {
	before, ok, err := k.load(ctx, c.Source)
	if err != nil {
		return before, after, err
	}
	if !ok {
		return before, after, errorsmod.Wrapf(pledgeway.ErrState, "validators agreed on no batch for source %.80q", c.Source)
	}
	after, err = before.Follow(c.Chunks)
	return before, after, err
}

// ApplyPayload stores the chunks.
func (s slot) ApplyPayload(ctx sdk.Context, data []byte) error {
	sources, err := types.DecodePayload(data)
	if err != nil {
		return err
	}
	for _, c := range sources {
		before, after, err := s.k.follow(ctx, c)
		if err != nil {
			return err
		}
		if err := s.k.store(ctx, after, c.Chunks); err != nil {
			return err
		}
		ctx.EventManager().EmitEvent(newEvent("WalletBatchStored", after.Source,
			number("publication", after.Publication), sdk.NewAttribute("batch", hex.EncodeToString(after.Hash)),
			number("changes", uint64(before.Remaining-after.Remaining)), number("remaining", uint64(after.Remaining))))
	}
	return nil
}

// store applies chunks and moves the load behind them.
func (k *Keeper) store(ctx sdk.Context, l types.Load, chunks []types.Chunk) error {
	u, err := k.newUpdate(ctx, types.Membership{
		Source: l.Source, Version: l.Version, Publication: l.Publication, Evidence: l.Evidence, VoteDigest: l.Hash,
		SignedHeight: l.SignedHeight, Power: l.Power, TotalPower: l.TotalPower,
	})
	if err != nil {
		return err
	}
	// The additions may come before the removals that make room for them.
	// Validators checked the limit for the finished list.
	u.maxListed *= 2
	before := u.index.Index
	for _, chunk := range chunks {
		for _, c := range chunk.Changes {
			if err := u.set(ctx, c); errors.Is(err, errNotApplied) {
				ctx.Logger().Info("a change of a batch does not apply", "source", l.Source, "publication", l.Publication, "err", err)
			} else if err != nil {
				return err
			}
		}
	}
	if u.index.Index != before {
		if err := k.Indexes.Set(ctx, l.Source, u.index); err != nil {
			return err
		}
	}
	if l.Remaining == 0 {
		return k.Loads.Remove(ctx, l.Source)
	}
	return k.Loads.Set(ctx, l.Source, l)
}
