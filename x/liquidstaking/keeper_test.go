package liquidstaking_test

import (
	"testing"

	"cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/crypto/keys/ed25519"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	distrtypes "github.com/cosmos/cosmos-sdk/x/distribution/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/stretchr/testify/require"
	"github.com/terra-money/core/v2/app/test_helpers"
	ls "github.com/terra-money/core/v2/x/liquidstaking"
)

func TestStakeOnCandidateKeepers(t *testing.T) {
	s := new(test_helpers.AppTestSuite)
	s.SetT(t)
	s.Setup()
	k := s.App.Keepers
	ctx := s.Ctx
	params := stakingtypes.DefaultParams()
	params.BondDenom = "uluna"
	require.NoError(t, k.StakingKeeper.SetParams(ctx, params))
	pub := ed25519.GenPrivKey().PubKey()
	validatorAddr := sdk.ValAddress(pub.Address())
	v, err := stakingtypes.NewValidator(validatorAddr.String(), pub, stakingtypes.Description{})
	require.NoError(t, err)
	v.Status = stakingtypes.Bonded
	require.NoError(t, k.StakingKeeper.SetValidator(ctx, v))
	require.NoError(t, k.StakingKeeper.SetValidatorByConsAddr(ctx, v))
	require.NoError(t, k.StakingKeeper.Hooks().AfterValidatorCreated(ctx, validatorAddr))
	keeper, err := ls.NewKeeper(k.BankKeeper, k.StakingKeeper, k.DistrKeeper, []ls.Target{{Validator: validatorAddr, Weight: 1}})
	require.NoError(t, err)
	first, second := s.TestAccs[0], s.TestAccs[1]
	pool := authtypes.NewModuleAddress(ls.ModuleName)
	deposit := func(from sdk.AccAddress, n, min int64) (math.Int, error) {
		return keeper.Stake(ctx, from, sdk.NewInt64Coin("uluna", n), math.NewInt(min), ctx.BlockHeight())
	}
	balance := func(who sdk.AccAddress, denom string) int64 {
		return k.BankKeeper.GetBalance(ctx, who, denom).Amount.Int64()
	}
	minted, err := deposit(first, 1_000_000, 1_000_000)
	require.NoError(t, err)
	require.EqualValues(t, 1_000_000, minted.Int64())
	require.EqualValues(t, 1_000_000, balance(first, ls.ReceiptDenom))
	require.EqualValues(t, 0, balance(pool, "uluna"))
	del, err := k.StakingKeeper.GetDelegation(ctx, pool, validatorAddr)
	require.NoError(t, err)
	require.Equal(t, math.LegacyNewDec(1_000_000), del.Shares)

	// Ordinary transfers work; unsolicited native coins are outside backing.
	require.NoError(t, k.BankKeeper.SendCoins(ctx, first, second, sdk.NewCoins(sdk.NewInt64Coin(ls.ReceiptDenom, 10))))
	require.NoError(t, k.BankKeeper.SendCoins(ctx, first, pool, sdk.NewCoins(sdk.NewInt64Coin("uluna", 77))))
	reward := sdk.NewCoins(sdk.NewInt64Coin("uluna", 100_000))
	require.NoError(t, s.FundModule(distrtypes.ModuleName, reward))
	v, err = k.StakingKeeper.GetValidator(ctx, validatorAddr)
	require.NoError(t, err)
	require.NoError(t, k.DistrKeeper.AllocateTokensToValidator(ctx, v, sdk.NewDecCoinsFromCoins(reward...)))
	ctx = ctx.WithBlockHeight(ctx.BlockHeight() + 1)
	// With a reward pending, a rejected quote must also roll back reward collection.
	_, err = deposit(second, 110_000, 100_001)
	require.Error(t, err)
	require.EqualValues(t, 77, balance(pool, "uluna"))
	require.EqualValues(t, 10, balance(second, ls.ReceiptDenom))
	minted, err = deposit(second, 110_000, 100_000)
	require.NoError(t, err)
	require.EqualValues(t, 100_000, minted.Int64())
	require.EqualValues(t, 100_010, balance(second, ls.ReceiptDenom))
	require.EqualValues(t, 77, balance(pool, "uluna"))
	require.EqualValues(t, 1_210_000, balance(authtypes.NewModuleAddress(stakingtypes.BondedPoolName), "uluna"))

	ctx = ctx.WithBlockHeight(ctx.BlockHeight() + 1)
	slashed, err := k.StakingKeeper.Slash(ctx, sdk.ConsAddress(pub.Address()), ctx.BlockHeight(), 1, math.LegacyMustNewDecFromStr("0.11"))
	require.NoError(t, err)
	require.EqualValues(t, 110_000, slashed.Int64())
	minted, err = deposit(first, 100, 100)
	require.NoError(t, err)
	require.EqualValues(t, 100, minted.Int64())

	// A transfer to a blocked module fails after delegation and mint. Neither
	// staking shares, native funds nor bank receipt supply may escape that cache.
	blocked := authtypes.NewModuleAddress(authtypes.FeeCollectorName)
	delegationBefore, err := k.StakingKeeper.GetDelegation(ctx, pool, validatorAddr)
	require.NoError(t, err)
	blockedBefore := balance(blocked, "uluna")
	supplyBefore := k.BankKeeper.GetSupply(ctx, ls.ReceiptDenom)
	_, err = deposit(blocked, 50, 0)
	require.ErrorContains(t, err, "not allowed to receive")
	delegationAfter, err := k.StakingKeeper.GetDelegation(ctx, pool, validatorAddr)
	require.NoError(t, err)
	require.Equal(t, delegationBefore, delegationAfter)
	require.Equal(t, supplyBefore, k.BankKeeper.GetSupply(ctx, ls.ReceiptDenom))
	require.EqualValues(t, blockedBefore, balance(blocked, "uluna"))

	startBalance := balance(first, "uluna")
	startSupply := k.BankKeeper.GetSupply(ctx, ls.ReceiptDenom)
	_, err = deposit(first, startBalance+1, 0)
	require.Error(t, err)
	_, err = keeper.Stake(ctx, first, sdk.NewInt64Coin("uluna", 1), math.ZeroInt(), ctx.BlockHeight()-1)
	require.Error(t, err)
	v, err = k.StakingKeeper.GetValidator(ctx, validatorAddr)
	require.NoError(t, err)
	v.Jailed = true
	require.NoError(t, k.StakingKeeper.SetValidator(ctx, v))
	_, err = deposit(first, 100, 0)
	require.Error(t, err)
	require.Equal(t, startSupply, k.BankKeeper.GetSupply(ctx, ls.ReceiptDenom))
	require.EqualValues(t, startBalance, balance(first, "uluna"))
}
