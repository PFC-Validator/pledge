package keepers_test

import (
	"testing"
	"time"

	"cosmossdk.io/math"
	"github.com/stretchr/testify/require"

	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	vestingtypes "github.com/cosmos/cosmos-sdk/x/auth/vesting/types"
	distrkeeper "github.com/cosmos/cosmos-sdk/x/distribution/keeper"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"

	"github.com/terra-money/core/v2/x/alliance/testutil"
)

// A donation may clear delegations worth less than one base unit. Removing one
// must also settle x/distribution. Otherwise its starting info and historical
// reference outlive the delegation and distribution/reference-count breaks,
// which panics a zero-height export and any node using --inv-check-period.
func TestVestingDonationSettlesDustDelegation(t *testing.T) {
	app := testutil.Setup(t)
	ctx := app.NewContext(false).WithBlockHeight(2).WithBlockTime(time.Unix(1_700_000_000, 0).UTC())
	sk, dk := app.StakingKeeper, app.DistrKeeper
	vals, err := sk.GetAllValidators(ctx)
	require.NoError(t, err)
	require.Len(t, vals, 1)
	valAddr, err := sdk.ValAddressFromBech32(vals[0].GetOperator())
	require.NoError(t, err)
	checkReferences := func() {
		t.Helper()
		msg, broken := distrkeeper.ReferenceCountInvariant(dk)(ctx)
		require.False(t, broken, msg)
	}
	checkReferences()

	// After a 10% slash one token buys 1.11... shares, which are worth
	// fractionally less than one token when converted back.
	cons, err := vals[0].GetConsAddr()
	require.NoError(t, err)
	_, err = sk.Slash(ctx, cons, ctx.BlockHeight(), vals[0].GetConsensusPower(sk.PowerReduction(ctx)), math.LegacyNewDecWithPrec(1, 1))
	require.NoError(t, err)

	donor := testutil.AddTestAddrsIncremental(app, ctx, 1, sdk.NewCoins(sdk.NewInt64Coin(sdk.DefaultBondDenom, 1001)))[0]
	base := app.AccountKeeper.GetAccount(ctx, donor).(*authtypes.BaseAccount)
	now := ctx.BlockTime().Unix()
	vesting, err := vestingtypes.NewDelayedVestingAccount(base, sdk.NewCoins(sdk.NewInt64Coin(sdk.DefaultBondDenom, 1000)), now+100)
	require.NoError(t, err)
	app.AccountKeeper.SetAccount(ctx, vesting)

	delegate := stakingtypes.NewMsgDelegate(donor.String(), valAddr.String(), sdk.NewInt64Coin(sdk.DefaultBondDenom, 1))
	_, err = app.MsgServiceRouter().Handler(delegate)(ctx, delegate)
	require.NoError(t, err)
	checkReferences()

	donate := vestingtypes.NewMsgDonateAllVestingTokens(donor)
	_, err = app.MsgServiceRouter().Handler(donate)(ctx, donate)
	require.NoError(t, err)

	_, err = sk.GetDelegation(ctx, donor, valAddr)
	require.ErrorIs(t, err, stakingtypes.ErrNoDelegation)
	require.IsType(t, &authtypes.BaseAccount{}, app.AccountKeeper.GetAccount(ctx, donor))
	has, err := dk.HasDelegatorStartingInfo(ctx, valAddr, donor)
	require.NoError(t, err)
	require.False(t, has, "distribution still tracks the removed delegation")
	checkReferences()
}
