package keeper

import (
	"fmt"

	"cosmossdk.io/core/comet"
	errorsmod "cosmossdk.io/errors"
	abci "github.com/cometbft/cometbft/abci/types"
	cmttypes "github.com/cometbft/cometbft/types"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/voteext/types"
)

// ExtendVoteHandler collects this validator's data. Whatever goes wrong in a
// slot costs only that slot: an error here would stop the validator.
func (k *Keeper) ExtendVoteHandler() sdk.ExtendVoteHandler {
	return func(ctx sdk.Context, req *abci.RequestExtendVote) (*abci.ResponseExtendVote, error) {
		ctx = ctx.WithBlockTime(req.Time)
		e := types.Envelope{Version: types.EnvelopeVersion, Height: req.Height}
		for _, s := range k.slots {
			info := s.Info()
			data, err := extend(ctx, s)
			if err != nil {
				ctx.Logger().Error("a vote extension slot failed", "slot", info.Name, "height", req.Height, "err", err)
				continue
			}
			if len(data) > 0 {
				e.Slots = append(e.Slots, types.SlotData{Slot: info.Slot, Version: info.Version, Data: data})
			}
		}
		if len(e.Slots) == 0 {
			return &abci.ResponseExtendVote{}, nil
		}
		b, err := e.Marshal()
		if err == nil {
			// The other validators apply the same check.
			_, err = types.DecodeEnvelope(b, req.Height)
		}
		if err != nil {
			ctx.Logger().Error("the vote extension is not valid", "height", req.Height, "err", err)
			b = nil
		}
		return &abci.ResponseExtendVote{VoteExtension: b}, nil
	}
}

func extend(ctx sdk.Context, s types.Slot) (data []byte, err error) {
	defer recoverTo(&err)
	data, err = s.Extend(ctx)
	if limit := s.Info().MaxBytes; err == nil && len(data) > int(limit) {
		return nil, errorsmod.Wrapf(pledgeway.ErrLimit, "%d bytes are over %d", len(data), limit)
	}
	return data, err
}

// VerifyVoteExtensionHandler refuses only an extension that is too large to be
// carried. To refuse one is to refuse the precommit it came with, so a stricter
// rule could stop the chain when many validators run the same broken reader or
// another version. A malformed extension is accepted here and counts for
// nothing in the next block.
//
// The answer depends on nothing but the extension. Validators verify the same
// vote at different moments.
func (k *Keeper) VerifyVoteExtensionHandler() sdk.VerifyVoteExtensionHandler {
	return func(_ sdk.Context, req *abci.RequestVerifyVoteExtension) (*abci.ResponseVerifyVoteExtension, error) {
		if len(req.VoteExtension) > types.MaxExtensionBytes {
			return &abci.ResponseVerifyVoteExtension{Status: abci.ResponseVerifyVoteExtension_REJECT}, nil
		}
		return &abci.ResponseVerifyVoteExtension{Status: abci.ResponseVerifyVoteExtension_ACCEPT}, nil
	}
}

// PrepareProposalHandler puts the extensions of the last height in front of the
// transactions that next chooses. A proposer that cannot do so proposes its
// block without them.
func (k *Keeper) PrepareProposalHandler(next sdk.PrepareProposalHandler) sdk.PrepareProposalHandler {
	return func(ctx sdk.Context, req *abci.RequestPrepareProposal) (*abci.ResponsePrepareProposal, error) {
		if !carries(ctx) {
			return next(ctx, req)
		}
		tx, err := k.injected(ctx, req)
		if err != nil {
			ctx.Logger().Error("proposing a block without vote extensions", "height", req.Height, "err", err)
			return next(ctx, req)
		}
		rest := *req
		rest.MaxTxBytes -= txSize(tx)
		res, err := next(ctx, &rest)
		if err != nil {
			return nil, err
		}
		res.Txs = append([][]byte{tx}, res.Txs...)
		return res, nil
	}
}

func (k *Keeper) injected(ctx sdk.Context, req *abci.RequestPrepareProposal) (tx []byte, err error) {
	defer recoverTo(&err)
	c := k.collect(ctx, req.LocalLastCommit)
	if tx, err = types.EncodeCommitted(c); err != nil {
		return nil, err
	}
	room := req.MaxTxBytes - txSize(tx)
	if room < 0 {
		return nil, errorsmod.Wrapf(pledgeway.ErrLimit, "%d bytes of extensions do not fit into %d", txSize(tx), req.MaxTxBytes)
	}
	if _, err = k.verify(ctx, tx); err != nil {
		return nil, err
	}
	// Leave at least half of the block to the transactions.
	limit := int(min(room/2, types.MaxPayloadBytes))
	if c.Payloads = k.carry(ctx, limit); len(c.Payloads) == 0 {
		return tx, nil
	}
	with, err := types.EncodeCommitted(c)
	if err != nil || txSize(with) > req.MaxTxBytes {
		return tx, err
	}
	return with, nil
}

func txSize(tx []byte) int64 { return cmttypes.ComputeProtoSizeForTxs([]cmttypes.Tx{tx}) }

// ProcessProposalHandler refuses a block whose extensions are not exactly what
// the validators signed, or whose payloads they did not agree on before. A block without any is accepted, because waiting for
// a proposer that has them could stop the chain. next does not see the
// injected transaction.
func (k *Keeper) ProcessProposalHandler(next sdk.ProcessProposalHandler) sdk.ProcessProposalHandler {
	return func(ctx sdk.Context, req *abci.RequestProcessProposal) (*abci.ResponseProcessProposal, error) {
		if !carries(ctx) || len(req.Txs) == 0 || !types.IsCommitted(req.Txs[0]) {
			return next(ctx, req)
		}
		if _, err := k.verify(ctx, req.Txs[0]); err != nil {
			ctx.Logger().Error("refusing a block with wrong vote extensions", "height", req.Height,
				"proposer", sdk.ConsAddress(req.ProposerAddress).String(), "err", err)
			return &abci.ResponseProcessProposal{Status: abci.ResponseProcessProposal_REJECT}, nil
		}
		rest := *req
		rest.Txs = req.Txs[1:]
		return next(ctx, &rest)
	}
}

// PreBlocker runs next and then applies the extensions of the previous height.
// It verifies them again, because a node that catches up or replays never saw
// the proposal. Extensions that fail are ignored: more than two thirds of the
// validators have already decided the block.
func (k *Keeper) PreBlocker(next sdk.PreBlocker) sdk.PreBlocker {
	return func(ctx sdk.Context, req *abci.RequestFinalizeBlock) (*sdk.ResponsePreBlock, error) {
		if !carries(ctx) {
			return next(ctx, req)
		}
		var (
			committed types.CommittedExtensions
			err       = errorsmod.Wrap(pledgeway.ErrNotFound, "the block carries no vote extensions")
			size      int
		)
		// An upgrade in next may change stored keys, so verify in the state in
		// which the proposal was judged.
		if len(req.Txs) > 0 && types.IsCommitted(req.Txs[0]) {
			size = len(req.Txs[0])
			committed, err = k.verifyRecovered(ctx, req.Txs[0])
		}
		res, nextErr := next(ctx, req)
		if nextErr != nil {
			return res, nextErr
		}
		status, readErr := k.status(ctx)
		if readErr != nil {
			return nil, readErr
		}
		if err != nil {
			ctx.Logger().Info("no vote extensions to apply", "height", req.Height, "err", err)
			status.AbsentBlocks++
			status.LastAbsentHeight, status.LastAbsentProposer = req.Height, req.ProposerAddress
			// The modules have to know that this block hides what was signed.
			if _, err := k.apply(ctx, types.CommittedExtensions{
				Height: req.Height - 1, Votes: make([]types.CommittedExtension, ctx.CometInfo().GetLastCommit().Votes().Len()),
			}, false, status.LastBlockTime); err != nil {
				return nil, err
			}
		} else {
			if status.Last, err = k.apply(ctx, committed, true, status.LastBlockTime); err != nil {
				return nil, err
			}
			status.Last.Bytes = uint32(size)
		}
		status.LastBlockTime = ctx.BlockTime().Unix()
		return res, k.Status.Set(ctx, status)
	}
}

func (k *Keeper) verifyRecovered(ctx sdk.Context, tx []byte) (c types.CommittedExtensions, err error) {
	defer recoverTo(&err)
	return k.verify(ctx, tx)
}

// apply sorts the verified data by slot and runs each module on its part. carried
// is false for a block without extensions. It says only through its commit who
// was absent.
func (k *Keeper) apply(ctx sdk.Context, c types.CommittedExtensions, carried bool, signedTime int64) (types.Tally, error) {
	tally := types.Tally{SignedHeight: c.Height, AppliedHeight: c.Height + 1}
	// The proposer made the payloads on the state before this block, so they go
	// first.
	failed := map[uint32]bool{}
	for _, p := range c.Payloads {
		tally.PayloadBytes += uint32(len(p.Data))
		err := inCache(ctx, func(ctx sdk.Context) error {
			carrier, err := k.carrier(p)
			if err != nil {
				return err
			}
			return carrier.ApplyPayload(ctx, p.Data)
		})
		if err != nil {
			ctx.Logger().Error("a payload was not applied", "slot", p.Slot, "height", ctx.BlockHeight(), "err", err)
			failed[p.Slot] = true
		}
	}
	votes := make([]types.Votes, len(k.slots))
	validators, missing := make([]types.Validator, len(c.Votes)), make([]bool, len(c.Votes))
	last := ctx.CometInfo().GetLastCommit().Votes()
	for i, e := range c.Votes {
		v := last.Get(i)
		power := v.Validator().Power()
		tally.TotalPower += power
		validators[i] = types.Validator{Address: v.Validator().Address(), Power: power}
		if v.GetBlockIDFlag() != comet.BlockIDFlagCommit {
			missing[i] = true
			continue
		}
		if len(e.Signature) == 0 {
			missing[i] = carried
			tally.Omitted++
			continue
		}
		tally.Verified++
		tally.SignedPower += power
		if len(e.Extension) == 0 {
			tally.Empty++
			continue
		}
		envelope, err := types.DecodeEnvelope(e.Extension, c.Height)
		if err != nil {
			tally.Malformed++
			continue
		}
		for j, s := range k.slots {
			info := s.Info()
			for _, d := range envelope.Slots {
				if d.Slot == info.Slot && d.Version == info.Version && len(d.Data) <= int(info.MaxBytes) {
					votes[j].Votes = append(votes[j].Votes, types.Vote{Validator: v.Validator().Address(), Power: power, Data: d.Data})
				}
			}
		}
	}
	proposer := ctx.CometInfo().GetProposerAddress()
	unseen, err := k.Unseen(ctx, proposer, validators, missing)
	if err != nil {
		return tally, err
	}
	if tally.SignedPower*3 <= tally.TotalPower*2 {
		// A height ends with more than two thirds, so the proposer had more.
		unseen = tally.TotalPower - tally.SignedPower
	}
	for j, s := range k.slots {
		info := s.Info()
		votes[j].Height, votes[j].SignedTime, votes[j].TotalPower = c.Height, signedTime, tally.TotalPower
		votes[j].Unseen, votes[j].Proposer, votes[j].Validators = unseen, proposer, validators
		t := types.SlotTally{Slot: info.Slot, Name: info.Name, Validators: uint32(len(votes[j].Votes)), Failed: failed[info.Slot]}
		for _, v := range votes[j].Votes {
			t.Power += v.Power
		}
		if len(votes[j].Votes) > 0 || votes[j].Possible(0) {
			if err := inCache(ctx, func(ctx sdk.Context) error { return s.Apply(ctx, votes[j]) }); err != nil {
				ctx.Logger().Error("a vote extension slot was not applied", "slot", info.Name, "height", ctx.BlockHeight(), "err", err)
				t.Failed = true
			}
		}
		tally.Slots = append(tally.Slots, t)
	}
	return tally, nil
}

// inCache runs a module and drops its writes and events when it fails.
func inCache(ctx sdk.Context, run func(sdk.Context) error) error {
	cached, write := ctx.CacheContext()
	if err := recovered(func() error { return run(cached) }); err != nil {
		return err
	}
	write()
	return nil
}

func recovered(run func() error) (err error) {
	defer recoverTo(&err)
	return run()
}

func recoverTo(err *error) {
	if r := recover(); r != nil {
		*err = fmt.Errorf("panic: %v", r)
	}
}
