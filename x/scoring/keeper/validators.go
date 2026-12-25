package keeper

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"slices"

	"cosmossdk.io/collections"
	sdkmath "cosmossdk.io/math"
	abci "github.com/cometbft/cometbft/abci/types"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"
	govv1 "github.com/cosmos/cosmos-sdk/x/gov/types/v1"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"

	"github.com/terra-money/core/v2/x/scoring/types"
)

// observe counts the commit of the last block. What every member of the active
// set has in common is counted once for all of them, so an ordinary block
// writes one number, and one record for each absent validator.
func (k *Keeper) observe(ctx sdk.Context) error {
	votes := ctx.VoteInfos()
	if len(votes) == 0 {
		return nil
	}
	state, err := k.State.Get(ctx)
	if err != nil {
		return err
	}
	set := activeSet(votes)
	if !bytes.Equal(set, state.ActiveSet) {
		if err := k.changeSet(ctx, state, votes); err != nil {
			return err
		}
		state.ActiveSet = set
	}
	state.Blocks++
	for _, v := range votes {
		// The same rule as in x/slashing: a vote for no block is a signature.
		if v.BlockIdFlag != cmtproto.BlockIDFlagAbsent {
			continue
		}
		validator, err := k.signer(ctx, v.Validator.Address)
		if err != nil {
			continue
		}
		r, err := k.Validators.Get(ctx, validator.OperatorAddress)
		if err != nil {
			continue
		}
		r.Missed++
		if err := k.Validators.Set(ctx, r.Validator, r); err != nil {
			return err
		}
	}
	return k.State.Set(ctx, state)
}

// signer is the validator of a consensus address. For a few blocks after a
// change of its key, a validator still signs with the old one.
func (k *Keeper) signer(ctx sdk.Context, address sdk.ConsAddress) (stakingtypes.Validator, error) {
	v, err := k.staking.GetValidatorByConsAddr(ctx, address)
	if err != nil {
		return k.staking.ValidatorByHistoricalConsAddr(ctx, address)
	}
	return v, nil
}

// activeSet identifies the members of a commit, whatever their power.
func activeSet(votes []abci.VoteInfo) []byte {
	addresses := make([][]byte, len(votes))
	for i, v := range votes {
		addresses[i] = v.Validator.Address
	}
	slices.SortFunc(addresses, bytes.Compare)
	h := sha256.New()
	for _, a := range addresses {
		h.Write(a)
	}
	return h.Sum(nil)
}

// changeSet records who joined and who left before the block that is being
// counted. A validator that changed its consensus key did neither.
func (k *Keeper) changeSet(ctx sdk.Context, state types.State, votes []abci.VoteInfo) error {
	members := make(map[string]bool, len(votes))
	var operators []string
	for _, v := range votes {
		validator, err := k.signer(ctx, v.Validator.Address)
		if err != nil {
			k.log(ctx).Error("a signer is not a validator", "address", sdk.ConsAddress(v.Validator.Address).String(), "error", err)
			continue
		}
		members[validator.OperatorAddress] = true
		operators = append(operators, validator.OperatorAddress)
	}
	records, err := k.validators(ctx)
	if err != nil {
		return err
	}
	known := make(map[string]types.ValidatorRecord, len(records))
	for _, r := range records {
		known[r.Validator] = r
		if !r.Active || members[r.Validator] {
			continue
		}
		k.credit(ctx, &r, state.Blocks)
		r.Active = false
		if err := k.Validators.Set(ctx, r.Validator, r); err != nil {
			return err
		}
	}
	for _, operator := range operators {
		r, ok := known[operator]
		if ok && r.Active {
			continue
		}
		if !ok {
			r = types.NewValidatorRecord(operator, state.Period)
		}
		r.Active, r.ActiveSince, r.Counted = true, ctx.BlockTime().Unix(), state.Blocks
		if err := k.Validators.Set(ctx, operator, r); err != nil {
			return err
		}
	}
	return nil
}

func (k *Keeper) validators(ctx context.Context) ([]types.ValidatorRecord, error) {
	it, err := k.Validators.Iterate(ctx, nil)
	if err != nil {
		return nil, err
	}
	return it.Values()
}

// credit counts the blocks since a record was last touched, at the commission
// rate that applied to all of them.
func (k *Keeper) credit(ctx context.Context, r *types.ValidatorRecord, blocks uint64) {
	if !r.Active || blocks <= r.Counted {
		return
	}
	n := blocks - r.Counted
	r.Counted = blocks
	address, err := sdk.ValAddressFromBech32(r.Validator)
	if err != nil {
		return
	}
	validator, err := k.staking.GetValidator(ctx, address)
	if err != nil {
		return
	}
	r.Blocks += n
	r.Commission = r.Commission.Add(validator.Commission.Rate.MulInt64(int64(n)))
}

// Hooks are what other modules tell this one. They never return an error, for
// a slash, an edit or a vote has to go on without the count.
type Hooks struct {
	stakingtypes.StakingHooks
	k *Keeper
}

// Hooks returns the staking hooks.
func (k *Keeper) Hooks() Hooks {
	return Hooks{StakingHooks: stakingtypes.NewMultiStakingHooks(), k: k}
}

// record changes the record of a validator that has one.
func (k *Keeper) record(ctx context.Context, address sdk.ValAddress, change func(*types.ValidatorRecord, types.State)) {
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	err := func() error {
		r, err := k.Validators.Get(ctx, address.String())
		if err != nil {
			return err
		}
		state, err := k.State.Get(ctx)
		if err != nil {
			return err
		}
		change(&r, state)
		return k.Validators.Set(ctx, r.Validator, r)
	}()
	if err != nil && !errors.Is(err, collections.ErrNotFound) {
		k.log(sdkCtx).Error("a validator's record was not changed", "validator", address.String(), "error", err)
	}
}

// BeforeValidatorModified comes before a change of the commission rate, so
// what was earned at the old rate is counted at the old rate.
func (h Hooks) BeforeValidatorModified(ctx context.Context, address sdk.ValAddress) error {
	h.k.record(ctx, address, func(r *types.ValidatorRecord, s types.State) { h.k.credit(ctx, r, s.Blocks) })
	return nil
}

// BeforeValidatorSlashed counts a slash.
func (h Hooks) BeforeValidatorSlashed(ctx context.Context, address sdk.ValAddress, _ sdkmath.LegacyDec) error {
	h.k.record(ctx, address, func(r *types.ValidatorRecord, _ types.State) { r.Slashes++ })
	return nil
}

// GovHooks are the hooks of x/gov.
type GovHooks struct {
	govtypes.GovHooks
	k *Keeper
}

// GovHooks returns the governance hooks.
func (k *Keeper) GovHooks() GovHooks {
	return GovHooks{GovHooks: govtypes.NewMultiGovHooks(), k: k}
}

// AfterProposalVote remembers that an operator voted. x/gov deletes the votes
// when it has counted them.
func (h GovHooks) AfterProposalVote(ctx context.Context, proposal uint64, voter sdk.AccAddress) error {
	operator := sdk.ValAddress(voter).String()
	known, err := h.k.Validators.Has(ctx, operator)
	if err == nil && known {
		err = h.k.Ballots.Set(ctx, collections.Join(proposal, operator))
	}
	if err != nil {
		h.k.log(sdk.UnwrapSDKContext(ctx)).Error("a vote was not recorded", "proposal", proposal, "error", err)
	}
	return nil
}

// AfterProposalVotingPeriodEnded counts a proposal for every validator that
// was in the active set for the whole of it. An expedited proposal that turns
// into an ordinary one is not over yet.
func (h GovHooks) AfterProposalVotingPeriodEnded(ctx context.Context, id uint64) error {
	p, err := h.k.Proposal(ctx, id)
	if err != nil || p.Status == govv1.StatusVotingPeriod {
		return err
	}
	records, err := h.k.validators(ctx)
	if err != nil {
		return err
	}
	for _, r := range records {
		if !r.Active || p.VotingStartTime == nil || r.ActiveSince > p.VotingStartTime.Unix() {
			continue
		}
		voted, err := h.k.Ballots.Has(ctx, collections.Join(id, r.Validator))
		if err != nil {
			return err
		}
		r.Proposals++
		if voted {
			r.Votes++
		}
		if err := h.k.Validators.Set(ctx, r.Validator, r); err != nil {
			return err
		}
	}
	return h.k.Ballots.Clear(ctx, collections.NewPrefixedPairRange[uint64, string](id))
}

// forgetBallots drops the ballots of proposals that ended without the hook:
// those that were cancelled, and those that x/gov could not read.
func (k *Keeper) forgetBallots(ctx sdk.Context) error {
	var gone []uint64
	last := uint64(0)
	if err := k.Ballots.Walk(ctx, nil, func(key snapshotKey) (bool, error) {
		id := key.K1()
		if id == last {
			return false, nil
		}
		last = id
		p, err := k.Proposal(ctx, id)
		if errors.Is(err, collections.ErrNotFound) || err == nil && p.Status != govv1.StatusVotingPeriod {
			gone, err = append(gone, id), nil
		}
		return false, err
	}); err != nil {
		return err
	}
	for _, id := range gone {
		if err := k.Ballots.Clear(ctx, collections.NewPrefixedPairRange[uint64, string](id)); err != nil {
			return err
		}
	}
	return nil
}
