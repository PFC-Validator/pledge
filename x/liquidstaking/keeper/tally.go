package keeper

import (
	"context"
	"fmt"

	"cosmossdk.io/collections"
	"cosmossdk.io/core/address"
	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	govkeeper "github.com/cosmos/cosmos-sdk/x/gov/keeper"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"
	v1 "github.com/cosmos/cosmos-sdk/x/gov/types/v1"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"

	"github.com/terra-money/core/v2/x/liquidstaking/types"
)

// NewTally returns the governance tally with the stake delegated by this
// module left out. It is the SDK's default tally with two changes: the module's
// delegation shares are added to each validator's deductions, so no validator
// votes with them, and the module's delegated tokens are subtracted from the
// bonded total, so quorum is measured over stake that can vote.
//
// It needs only the staking keeper and the module's fixed delegator address,
// so the governance keeper can be built before this module's keeper.
func NewTally(sk govtypes.StakingKeeper, accounts address.Codec) govkeeper.CalculateVoteResultsAndVotingPowerFn {
	pool := authtypes.NewModuleAddress(types.DelegatorAccount)

	return func(ctx context.Context, k govkeeper.Keeper, proposal v1.Proposal) (math.LegacyDec, math.Int, map[v1.VoteOption]math.LegacyDec, error) {
		validators := make(map[string]v1.ValidatorGovInfo)
		totalValPower := math.ZeroInt()

		if err := sk.IterateBondedValidatorsByPower(ctx, func(_ int64, validator stakingtypes.ValidatorI) bool {
			valBz, err := sk.ValidatorAddressCodec().StringToBytes(validator.GetOperator())
			if err != nil {
				return false
			}
			power := validator.GetValidatorPower()
			validators[validator.GetOperator()] = v1.NewValidatorGovInfo(
				valBz, power, validator.GetDelegatorShares(), math.LegacyZeroDec(), v1.WeightedVoteOptions{},
			)
			totalValPower = totalValPower.Add(power)
			return false
		}); err != nil {
			return math.LegacyZeroDec(), math.ZeroInt(), nil, err
		}

		// Take the module's stake out before any vote is read. Its token value
		// is rounded down, which leaves the quorum base at most one base unit
		// per validator too high.
		if err := sk.IterateDelegations(ctx, pool, func(_ int64, delegation stakingtypes.DelegationI) bool {
			val, ok := validators[delegation.GetValidatorAddr()]
			if !ok || !val.DelegatorShares.IsPositive() {
				return false
			}
			val.DelegatorDeductions = val.DelegatorDeductions.Add(delegation.GetShares())
			validators[delegation.GetValidatorAddr()] = val
			held := delegation.GetShares().MulInt(val.BondedTokens).Quo(val.DelegatorShares).TruncateInt()
			totalValPower = totalValPower.Sub(held)
			return false
		}); err != nil {
			return math.LegacyZeroDec(), math.ZeroInt(), nil, err
		}

		totalVotingPower := math.LegacyZeroDec()
		results := map[v1.VoteOption]math.LegacyDec{
			v1.OptionYes:        math.LegacyZeroDec(),
			v1.OptionAbstain:    math.LegacyZeroDec(),
			v1.OptionNo:         math.LegacyZeroDec(),
			v1.OptionNoWithVeto: math.LegacyZeroDec(),
		}
		add := func(options v1.WeightedVoteOptions, power math.LegacyDec) {
			for _, option := range options {
				weight, _ := math.LegacyNewDecFromStr(option.Weight)
				results[option.Option] = results[option.Option].Add(power.Mul(weight))
			}
			totalVotingPower = totalVotingPower.Add(power)
		}

		rng := collections.NewPrefixedPairRange[uint64, sdk.AccAddress](proposal.Id)
		var votesToRemove []collections.Pair[uint64, sdk.AccAddress]
		err := k.Votes.Walk(ctx, rng, func(key collections.Pair[uint64, sdk.AccAddress], vote v1.Vote) (bool, error) {
			voter, err := accounts.StringToBytes(vote.Voter)
			if err != nil {
				return false, err
			}
			votesToRemove = append(votesToRemove, key)
			// The module's shares are already deducted. A vote recorded for
			// the module account itself, which nothing should produce, counts
			// for nothing.
			if pool.Equals(sdk.AccAddress(voter)) {
				return false, nil
			}

			valAddrStr, err := sk.ValidatorAddressCodec().BytesToString(voter)
			if err != nil {
				return false, err
			}
			if val, ok := validators[valAddrStr]; ok {
				val.Vote = vote.Options
				validators[valAddrStr] = val
			}

			// Deduct the voter's shares from each validator it delegates to
			// and count them for the voter.
			return false, sk.IterateDelegations(ctx, voter, func(_ int64, delegation stakingtypes.DelegationI) bool {
				valAddrStr := delegation.GetValidatorAddr()
				if val, ok := validators[valAddrStr]; ok {
					val.DelegatorDeductions = val.DelegatorDeductions.Add(delegation.GetShares())
					validators[valAddrStr] = val
					add(vote.Options, delegation.GetShares().MulInt(val.BondedTokens).Quo(val.DelegatorShares))
				}
				return false
			})
		})
		if err != nil {
			return math.LegacyZeroDec(), math.ZeroInt(), nil, fmt.Errorf("error while iterating delegations: %w", err)
		}

		for _, key := range votesToRemove {
			if err := k.Votes.Remove(ctx, key); err != nil {
				return math.LegacyDec{}, math.ZeroInt(), nil, fmt.Errorf("error while removing vote (%d/%s): %w", key.K1(), key.K2(), err)
			}
		}

		// A validator that voted carries the shares of its delegators who did
		// not vote, never the module's.
		for _, val := range validators {
			if len(val.Vote) == 0 {
				continue
			}
			remaining := val.DelegatorShares.Sub(val.DelegatorDeductions)
			add(val.Vote, remaining.MulInt(val.BondedTokens).Quo(val.DelegatorShares))
		}

		return totalVotingPower, totalValPower, results, nil
	}
}
