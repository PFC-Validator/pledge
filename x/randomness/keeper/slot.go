package keeper

import (
	"encoding/hex"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/randomness/beacon"
	"github.com/terra-money/core/v2/x/randomness/types"
	voteext "github.com/terra-money/core/v2/x/voteext/types"
)

// Slot returns the module's part of the vote extension.
func (k *Keeper) Slot() voteext.Slot { return slot{k} }

type slot struct{ k *Keeper }

func (slot) Info() voteext.SlotInfo {
	return voteext.SlotInfo{Slot: voteext.SlotRandomness, Name: types.ModuleName, Version: types.SlotVersion, MaxBytes: types.MaxSlotBytes}
}

// Extend signs the oldest rounds that still need this validator's share. The
// context's height is the one being voted on, so a cutoff below it is final.
func (s slot) Extend(ctx sdk.Context) ([]byte, error) {
	if s.k.signer == nil {
		return nil, nil
	}
	var out types.BeaconSlot
	err := s.k.Pending.Walk(ctx, nil, func(id roundID) (bool, error) {
		r, err := s.k.Rounds.Get(ctx, id)
		if err != nil {
			return true, err
		}
		index, ok := s.k.signer.Index(r.Epoch, r.KeyId)
		if !ok || ctx.BlockHeight() <= r.CutoffHeight {
			return false, nil
		}
		if has, err := s.k.Shares.Has(ctx, collections.Join3(r.Epoch, r.Number, index)); err != nil || has {
			return err != nil, err
		}
		signature, err := s.k.signer.Sign(r.Epoch, r.Message(ctx.ChainID()))
		if err != nil {
			// One bad key must not keep the other rounds from their shares.
			ctx.Logger().Error("cannot sign a randomness round", "round", roundName(r.Epoch, r.Number), "err", err)
			return false, nil
		}
		out.Shares = append(out.Shares, types.Share{Epoch: r.Epoch, Round: r.Number, Signature: signature})
		return len(out.Shares) == types.MaxSharesPerSlot, nil
	})
	if err != nil || len(out.Shares) == 0 {
		return nil, err
	}
	return out.Marshal()
}

// openRound is a pending round while a block's shares are added to it. A round
// that takes no shares is kept as closed, so that it is read only once.
type openRound struct {
	types.Round
	epoch  types.Epoch
	have   map[uint32]bool
	closed bool
}

// Apply adds the shares of the previous height to their rounds and publishes
// each round that reaches its threshold. A share counts once, only from the
// validator that holds its index, only for a pending round of a stored epoch,
// and only when it was signed above the cutoff.
func (s slot) Apply(ctx sdk.Context, votes voteext.Votes) error {
	type sent struct {
		validator string
		shares    []types.Share
	}
	var all []sent
	for _, v := range votes.Votes {
		validator := sdk.ConsAddress(v.Validator).String()
		shares, err := types.DecodeSlot(v.Data)
		if err != nil {
			ctx.Logger().Info("ignoring a randomness slot", "validator", validator, "err", err)
			continue
		}
		all = append(all, sent{validator, shares})
	}
	rounds := map[roundKey]*openRound{}
	checks := 0
	for i := range types.MaxSharesPerSlot {
		for _, v := range all {
			if i >= len(v.shares) {
				continue
			}
			share := v.shares[i]
			r, err := s.k.open(ctx, rounds, share, votes.Height)
			if err != nil {
				return err
			}
			if r.closed {
				continue
			}
			p, ok := r.epoch.Participant(v.validator)
			if !ok || r.have[p.Index] {
				continue
			}
			if checks == types.MaxChecksPerBlock {
				return nil
			}
			checks++
			if err := beacon.Verify(p.PublicShare, r.Message(ctx.ChainID()), share.Signature); err != nil {
				ctx.Logger().Info("ignoring a randomness share", "validator", v.validator, "round", roundName(r.Epoch, r.Number), "err", err)
				continue
			}
			if err := s.k.Shares.Set(ctx, collections.Join3(r.Epoch, r.Number, p.Index), share.Signature); err != nil {
				return err
			}
			r.have[p.Index] = true
			if len(r.have) < int(r.epoch.Key.Threshold) {
				continue
			}
			if err := s.k.publish(ctx, r.epoch, r.Round); err != nil {
				return err
			}
			r.closed = true
		}
	}
	return nil
}

type roundKey struct{ epoch, round uint64 }

func (k *Keeper) open(ctx sdk.Context, rounds map[roundKey]*openRound, share types.Share, signedHeight int64) (*openRound, error) {
	key := roundKey{share.Epoch, share.Round}
	if r, ok := rounds[key]; ok {
		return r, nil
	}
	r := &openRound{closed: true, have: map[uint32]bool{}}
	rounds[key] = r
	id := collections.Join(share.Epoch, share.Round)
	pending, err := k.Pending.Has(ctx, id)
	if err != nil || !pending {
		return r, err
	}
	if r.Round, err = k.Rounds.Get(ctx, id); err != nil {
		return r, err
	}
	if signedHeight <= r.CutoffHeight {
		return r, nil
	}
	if r.epoch, err = k.epoch(ctx, share.Epoch); err != nil {
		return r, err
	}
	indices, err := k.received(ctx, r.Round)
	if err != nil {
		return r, err
	}
	for _, index := range indices {
		r.have[index] = true
	}
	r.closed = false
	return r, nil
}

// publish combines the stored shares of a round into its output.
func (k *Keeper) publish(ctx sdk.Context, e types.Epoch, r types.Round) error {
	var shares []beacon.Share
	err := k.Shares.Walk(ctx, collections.NewSuperPrefixedTripleRange[uint64, uint64, uint32](r.Epoch, r.Number),
		func(key collections.Triple[uint64, uint64, uint32], signature []byte) (bool, error) {
			shares = append(shares, beacon.Share{Index: key.K3(), Signature: signature})
			r.Contributors = append(r.Contributors, key.K3())
			return false, nil
		})
	if err != nil {
		return err
	}
	if r.Signature, err = beacon.Recover(shares, int(e.Key.Threshold)); err != nil {
		return err
	}
	if err := beacon.Verify(e.Key.Public(), r.Message(ctx.ChainID()), r.Signature); err != nil {
		return err
	}
	r.Output, r.Status = beacon.Output(r.Signature), types.RoundStatus_ROUND_STATUS_READY
	if err := k.resolve(ctx, r); err != nil {
		return err
	}
	ctx.EventManager().EmitEvent(newEvent("RoundReady", roundName(r.Epoch, r.Number),
		sdk.NewAttribute("key_id", hex.EncodeToString(r.KeyId)),
		sdk.NewAttribute("signature", hex.EncodeToString(r.Signature)),
		sdk.NewAttribute("output", hex.EncodeToString(r.Output))))
	return nil
}
