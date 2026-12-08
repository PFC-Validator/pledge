// Package liquidstaking implements the v2.23 native staking receipt.
package liquidstaking

import (
	"bytes"
	"errors"
	"fmt"
	"math/big"
	"sort"

	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	bankkeeper "github.com/cosmos/cosmos-sdk/x/bank/keeper"
	distrkeeper "github.com/cosmos/cosmos-sdk/x/distribution/keeper"
	stakingkeeper "github.com/cosmos/cosmos-sdk/x/staking/keeper"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
)

const (
	ModuleName   = "liquidstaking"
	ReceiptDenom = "uxluna"
	MaxTargets   = 100
)

type Target struct {
	Validator sdk.ValAddress
	Weight    uint32
}

type Keeper struct {
	bank        bankkeeper.Keeper
	staking     *stakingkeeper.Keeper
	rewards     distrkeeper.Keeper
	targets     []Target
	totalWeight int64
}

// NewKeeper receives the pool's fixed validator roster from the application.
// Replacing that roster requires migrating its existing delegations first.
func NewKeeper(bank bankkeeper.Keeper, staking *stakingkeeper.Keeper, rewards distrkeeper.Keeper, targets []Target) (*Keeper, error) {
	if len(targets) == 0 || len(targets) > MaxTargets {
		return nil, fmt.Errorf("liquid staking requires between 1 and %d targets", MaxTargets)
	}
	k := &Keeper{bank: bank, staking: staking, rewards: rewards}
	for _, target := range targets {
		if err := sdk.VerifyAddressFormat(target.Validator); err != nil {
			return nil, err
		}
		if target.Weight == 0 {
			return nil, errors.New("validator weight must be positive")
		}
		k.targets = append(k.targets, Target{bytes.Clone(target.Validator), target.Weight})
		k.totalWeight += int64(target.Weight)
	}
	sort.Slice(k.targets, func(i, j int) bool { return bytes.Compare(k.targets[i].Validator, k.targets[j].Validator) < 0 })
	for i := 1; i < len(k.targets); i++ {
		if bytes.Equal(k.targets[i-1].Validator, k.targets[i].Validator) {
			return nil, errors.New("duplicate validator")
		}
	}
	return k, nil
}

// Stake runs under the authenticated depositor's identity. Reconcile accrued
// rewards and slashed positions before pricing, then delegate and issue shares
// in one cached context. All amounts are in native bank base units.
func (k *Keeper) Stake(ctx sdk.Context, depositor sdk.AccAddress, deposit sdk.Coin, minShares math.Int, deadlineHeight int64) (math.Int, error) {
	if err := sdk.VerifyAddressFormat(depositor); err != nil {
		return math.Int{}, err
	}
	if deposit.Amount.IsNil() || !deposit.IsValid() || !deposit.IsPositive() || minShares.IsNil() || minShares.IsNegative() {
		return math.Int{}, errors.New("invalid deposit or minimum shares")
	}
	if deadlineHeight <= 0 || deadlineHeight < ctx.BlockHeight() {
		return math.Int{}, errors.New("stake deadline has passed")
	}
	cache, commit := ctx.CacheContext()
	denom, err := k.staking.BondDenom(cache)
	if err != nil {
		return math.Int{}, err
	}
	if deposit.Denom != denom || denom == ReceiptDenom {
		return math.Int{}, errors.New("deposit must use the native bond denom, distinct from the receipt")
	}
	pool := authtypes.NewModuleAddress(ModuleName)
	validators, backing, rewards, err := k.reconcile(cache, pool, denom)
	if err != nil {
		return math.Int{}, err
	}
	supply := k.bank.GetSupply(cache, ReceiptDenom).Amount
	shares, err := quote(deposit.Amount, supply, backing)
	if err != nil {
		return math.Int{}, err
	}
	if shares.LT(minShares) {
		return math.Int{}, errors.New("deposit would issue fewer than the minimum shares")
	}
	if err := k.bank.SendCoinsFromAccountToModule(cache, depositor, ModuleName, sdk.NewCoins(deposit)); err != nil {
		return math.Int{}, err
	}
	for i, amount := range k.allocate(deposit.Amount.Add(rewards)) {
		if amount.IsZero() {
			continue
		}
		if _, err := k.staking.Delegate(cache, pool, amount, stakingtypes.Unbonded, validators[i], true); err != nil {
			return math.Int{}, err
		}
	}
	receipt := sdk.NewCoins(sdk.NewCoin(ReceiptDenom, shares))
	if err := k.bank.MintCoins(cache, ModuleName, receipt); err != nil {
		return math.Int{}, err
	}
	if err := k.bank.SendCoinsFromModuleToAccount(cache, ModuleName, depositor, receipt); err != nil {
		return math.Int{}, err
	}
	commit()
	return shares, nil
}

// Withdraw only attributable rewards. Unsolicited bank balances and non-bond
// rewards never enter the price. Value each delegation as an exact fraction so
// splitting the pool over validators cannot discard backing before the quote.
func (k *Keeper) reconcile(ctx sdk.Context, pool sdk.AccAddress, denom string) ([]stakingtypes.Validator, *big.Rat, math.Int, error) {
	validators := make([]stakingtypes.Validator, len(k.targets))
	backing := new(big.Rat)
	rewards := math.ZeroInt()
	dest, err := k.rewards.GetDelegatorWithdrawAddr(ctx, pool)
	if err != nil {
		return nil, nil, math.Int{}, err
	}
	if !bytes.Equal(dest, pool) {
		return nil, nil, math.Int{}, errors.New("pool withdrawal address changed")
	}
	for i, target := range k.targets {
		v, err := k.staking.GetValidator(ctx, target.Validator)
		if err != nil {
			return nil, nil, math.Int{}, err
		}
		if !v.IsBonded() || v.Jailed || v.InvalidExRate() {
			return nil, nil, math.Int{}, fmt.Errorf("validator %s cannot accept a deposit", target.Validator)
		}
		validators[i] = v
		d, err := k.staking.GetDelegation(ctx, pool, target.Validator)
		if errors.Is(err, stakingtypes.ErrNoDelegation) {
			continue
		}
		if err != nil {
			return nil, nil, math.Int{}, err
		}
		value := new(big.Int).Mul(d.Shares.BigInt(), v.Tokens.BigInt())
		backing.Add(backing, new(big.Rat).SetFrac(value, v.DelegatorShares.BigInt()))
		coins, err := k.rewards.WithdrawDelegationRewards(ctx, pool, target.Validator)
		if err != nil {
			return nil, nil, math.Int{}, err
		}
		rewards = rewards.Add(coins.AmountOf(denom))
	}
	backing.Add(backing, new(big.Rat).SetInt(rewards.BigInt()))
	return validators, backing, rewards, nil
}

func quote(deposit, supply math.Int, backing *big.Rat) (math.Int, error) {
	if supply.IsZero() && backing.Sign() == 0 {
		return deposit, nil
	}
	if supply.IsZero() || backing.Sign() <= 0 {
		return math.Int{}, errors.New("receipt supply and backing need reconciliation")
	}
	value := new(big.Int).Mul(deposit.BigInt(), supply.BigInt())
	value.Mul(value, backing.Denom()).Quo(value, backing.Num())
	if value.BitLen() > math.MaxBitLen {
		return math.Int{}, errors.New("share amount exceeds the bank integer range")
	}
	shares := math.NewIntFromBigInt(value)
	if _, err := supply.SafeAdd(shares); err != nil {
		return math.Int{}, err
	}
	if shares.IsZero() {
		return math.Int{}, errors.New("deposit rounds to zero shares")
	}
	return shares, nil
}

// Allocate floors first. Assign the fewer-than-N leftover units in address order.
func (k *Keeper) allocate(total math.Int) []math.Int {
	amounts := make([]math.Int, len(k.targets))
	left := total
	for i, target := range k.targets {
		n := new(big.Int).Mul(total.BigInt(), big.NewInt(int64(target.Weight)))
		amounts[i] = math.NewIntFromBigInt(n.Quo(n, big.NewInt(k.totalWeight)))
		left = left.Sub(amounts[i])
	}
	for i := int64(0); i < left.Int64(); i++ {
		amounts[i] = amounts[i].AddRaw(1)
	}
	return amounts
}
