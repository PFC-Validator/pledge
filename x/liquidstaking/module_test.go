package liquidstaking_test

import (
	"testing"

	"cosmossdk.io/math"

	"github.com/cosmos/cosmos-sdk/crypto/keys/ed25519"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	distrtypes "github.com/cosmos/cosmos-sdk/x/distribution/types"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/stretchr/testify/require"
	"github.com/terra-money/core/v2/app/test_helpers"
	ls "github.com/terra-money/core/v2/x/liquidstaking"
)

func TestModuleParamsAuthorityAndExport(t *testing.T) {
	s := new(test_helpers.AppTestSuite)
	s.SetT(t)
	s.Setup()
	k, ctx, cdc := s.App.Keepers, s.Ctx, s.EncodingConfig.Marshaler
	authority := k.GovKeeper.GetAuthority()
	m := ls.NewAppModule(k.GetKey(ls.ModuleName), k.BankKeeper, k.StakingKeeper, k.DistrKeeper, authority)
	m.InitGenesis(ctx, cdc, m.DefaultGenesis(cdc))
	got, err := m.Params(ctx, &ls.QueryParamsRequest{})
	require.NoError(t, err)
	require.False(t, got.Params.Enabled)
	require.Empty(t, got.Params.Targets)
	target := ls.ValidatorWeight{Validator: sdk.ValAddress(s.TestAccs[0]).String(), Weight: 1}
	other := ls.ValidatorWeight{Validator: sdk.ValAddress(s.TestAccs[1]).String(), Weight: 2}
	params := ls.Params{Targets: []ls.ValidatorWeight{target, other}}
	_, err = m.SetParams(ctx, &ls.MsgSetParams{Authority: s.TestAccs[0].String(), Params: params})
	require.ErrorContains(t, err, "only governance")
	_, err = m.SetParams(ctx, &ls.MsgSetParams{Authority: authority, Params: ls.Params{Enabled: true}})
	require.Error(t, err)
	_, err = m.SetParams(ctx, &ls.MsgSetParams{Authority: authority, Params: ls.Params{Targets: []ls.ValidatorWeight{target, target}}})
	require.Error(t, err)
	_, err = m.SetParams(ctx, &ls.MsgSetParams{Authority: authority, Params: params})
	require.NoError(t, err)
	// The stored roster is canonical regardless of governance's input order.
	reordered := ls.Params{Targets: []ls.ValidatorWeight{other, target}}
	_, err = m.SetParams(ctx, &ls.MsgSetParams{Authority: authority, Params: reordered})
	require.NoError(t, err)
	_, err = m.SetParams(ctx, &ls.MsgSetParams{Authority: authority, Params: ls.Params{}})
	require.ErrorContains(t, err, "MsgAddValidator or MsgRemoveValidator")
	export := m.ExportGenesis(ctx, cdc)
	require.NoError(t, m.ValidateGenesis(cdc, s.EncodingConfig.TxConfig, export))
	m.InitGenesis(ctx, cdc, export)
	got, err = m.Params(ctx, &ls.QueryParamsRequest{})
	require.NoError(t, err)
	require.Equal(t, params.Enabled, got.Params.Enabled)
	require.ElementsMatch(t, params.Targets, got.Params.Targets)
}

func TestUpgradePreservesExistingReceiptDenom(t *testing.T) {
	s := new(test_helpers.AppTestSuite)
	s.SetT(t)
	s.Setup()
	k, ctx, cdc := s.App.Keepers, s.Ctx, s.EncodingConfig.Marshaler
	existing := banktypes.Metadata{Base: ls.ReceiptDenom, Display: "another", DenomUnits: []*banktypes.DenomUnit{{Denom: ls.ReceiptDenom}, {Denom: "another", Exponent: 6}}}
	k.BankKeeper.SetDenomMetaData(ctx, existing)
	require.NoError(t, s.FundAcc(s.TestAccs[0], sdk.NewCoins(sdk.NewInt64Coin(ls.ReceiptDenom, 1))))
	m := ls.NewAppModule(k.GetKey(ls.ModuleName), k.BankKeeper, k.StakingKeeper, k.DistrKeeper, k.GovKeeper.GetAuthority())
	m.InitGenesis(ctx, cdc, m.DefaultGenesis(cdc))
	old, ok := k.BankKeeper.GetDenomMetaData(ctx, ls.ReceiptDenom)
	require.True(t, ok)
	require.Equal(t, existing, old)
	_, err := m.SetParams(ctx, &ls.MsgSetParams{Authority: k.GovKeeper.GetAuthority(), Params: ls.Params{Enabled: true, Targets: []ls.ValidatorWeight{{Validator: sdk.ValAddress(s.TestAccs[0]).String(), Weight: 1}}}})
	require.ErrorContains(t, err, "already has a supply")
}

func TestGovernanceRosterRotation(t *testing.T) {
	s := new(test_helpers.AppTestSuite)
	s.SetT(t)
	s.Setup()
	k, ctx, cdc := s.App.Keepers, s.Ctx, s.EncodingConfig.Marshaler
	params := stakingtypes.DefaultParams()
	params.BondDenom = "uluna"
	require.NoError(t, k.StakingKeeper.SetParams(ctx, params))
	authority := k.GovKeeper.GetAuthority()
	m := ls.NewAppModule(k.GetKey(ls.ModuleName), k.BankKeeper, k.StakingKeeper, k.DistrKeeper, authority)
	m.InitGenesis(ctx, cdc, m.DefaultGenesis(cdc))
	newValidator := func() sdk.ValAddress {
		pub := ed25519.GenPrivKey().PubKey()
		addr := sdk.ValAddress(pub.Address())
		v, err := stakingtypes.NewValidator(addr.String(), pub, stakingtypes.Description{})
		require.NoError(t, err)
		v.Status = stakingtypes.Bonded
		require.NoError(t, k.StakingKeeper.SetValidator(ctx, v))
		require.NoError(t, k.StakingKeeper.SetValidatorByConsAddr(ctx, v))
		require.NoError(t, k.StakingKeeper.Hooks().AfterValidatorCreated(ctx, addr))
		return addr
	}
	a, b := newValidator(), newValidator()
	add := func(signer string, v sdk.ValAddress, weight uint32) error {
		_, err := m.AddValidator(ctx, &ls.MsgAddValidator{Authority: signer, Validator: v.String(), Weight: weight})
		return err
	}
	remove := func(signer string, v sdk.ValAddress) error {
		_, err := m.RemoveValidator(ctx, &ls.MsgRemoveValidator{Authority: signer, Validator: v.String()})
		return err
	}
	roster := func() ls.Params {
		resp, err := m.Params(ctx, &ls.QueryParamsRequest{})
		require.NoError(t, err)
		return resp.Params
	}
	wallet := s.TestAccs[0]
	require.ErrorIs(t, add(wallet.String(), a, 1), govtypes.ErrInvalidSigner)
	require.ErrorIs(t, remove(wallet.String(), a), govtypes.ErrInvalidSigner)
	require.Error(t, add(authority, a, 0))
	require.NoError(t, add(authority, a, 1))
	require.ErrorContains(t, add(authority, a, 2), "duplicate")
	require.ErrorContains(t, remove(authority, b), "not on the roster")
	p := roster()
	p.Enabled = true
	_, err := m.SetParams(ctx, &ls.MsgSetParams{Authority: authority, Params: p})
	require.NoError(t, err)
	// Removing the last empty position closes issuance. Adding a target does not reopen it.
	require.NoError(t, remove(authority, a))
	require.False(t, roster().Enabled)
	require.NoError(t, add(authority, a, 1))
	require.NoError(t, add(authority, b, 1))
	p = roster()
	p.Enabled = true
	_, err = m.SetParams(ctx, &ls.MsgSetParams{Authority: authority, Params: p})
	require.NoError(t, err)
	_, err = m.Stake(ctx, &ls.MsgStake{Depositor: wallet.String(), Deposit: sdk.NewInt64Coin("uluna", 2000), MinShares: "2000", DeadlineHeight: 100})
	require.NoError(t, err)
	pool := authtypes.NewModuleAddress(ls.ModuleName)
	rewards := sdk.NewCoins(sdk.NewInt64Coin("uluna", 100))
	require.NoError(t, s.FundModule(distrtypes.ModuleName, rewards.Add(rewards...)))
	for _, addr := range []sdk.ValAddress{a, b} {
		v, err := k.StakingKeeper.GetValidator(ctx, addr)
		require.NoError(t, err)
		require.NoError(t, k.DistrKeeper.AllocateTokensToValidator(ctx, v, sdk.NewDecCoinsFromCoins(rewards...)))
	}
	ctx = ctx.WithBlockHeight(ctx.BlockHeight() + 1)
	require.NoError(t, k.BankKeeper.SendCoins(ctx, wallet, pool, sdk.NewCoins(sdk.NewInt64Coin("uluna", 17))))
	// Slashing the first position changes its exchange rate. The rebalance must use
	// actual underlying tokens for the two old positions, rather than adding shares.
	ctx = ctx.WithBlockHeight(ctx.BlockHeight() + 1)
	valA, err := k.StakingKeeper.GetValidator(ctx, a)
	require.NoError(t, err)
	consA, err := valA.GetConsAddr()
	require.NoError(t, err)
	slashed, err := k.StakingKeeper.Slash(ctx, consA, ctx.BlockHeight(), 1, math.LegacyMustNewDecFromStr("0.0002"))
	require.NoError(t, err)
	require.EqualValues(t, 200, slashed.Int64())
	c := newValidator()
	require.NoError(t, add(authority, c, 2))
	balance := func(a sdk.ValAddress) int64 {
		d, err := k.StakingKeeper.GetDelegation(ctx, pool, a)
		require.NoError(t, err)
		v, err := k.StakingKeeper.GetValidator(ctx, a)
		require.NoError(t, err)
		return v.TokensFromShares(d.Shares).TruncateInt().Int64()
	}
	require.EqualValues(t, 500, balance(a))
	require.EqualValues(t, 500, balance(b))
	require.EqualValues(t, 1000, balance(c))
	before := roster()
	require.ErrorIs(t, remove(authority, c), stakingtypes.ErrTransitiveRedelegation)
	require.Equal(t, before, roster())
	require.EqualValues(t, 1000, balance(c))
	jailed, err := k.StakingKeeper.GetValidator(ctx, b)
	require.NoError(t, err)
	jailed.Jailed = true
	require.NoError(t, k.StakingKeeper.SetValidator(ctx, jailed))
	require.NoError(t, remove(authority, b))
	require.ElementsMatch(t, []ls.ValidatorWeight{{Validator: a.String(), Weight: 1}, {Validator: c.String(), Weight: 2}}, roster().Targets)
	_, err = k.StakingKeeper.GetDelegation(ctx, pool, b)
	require.ErrorIs(t, err, stakingtypes.ErrNoDelegation)
	require.EqualValues(t, 2000, balance(a)+balance(c))
	require.Contains(t, []int64{666, 667}, balance(a))
	require.EqualValues(t, 17, k.BankKeeper.GetBalance(ctx, pool, "uluna").Amount.Int64())
	require.EqualValues(t, 2000, k.BankKeeper.GetSupply(ctx, ls.ReceiptDenom).Amount.Int64())
	m.InitGenesis(ctx, cdc, m.ExportGenesis(ctx, cdc))
	require.Len(t, roster().Targets, 2)
	_, err = m.Stake(ctx, &ls.MsgStake{Depositor: wallet.String(), Deposit: sdk.NewInt64Coin("uluna", 100), MinShares: "100", DeadlineHeight: 100})
	require.NoError(t, err)
	require.EqualValues(t, 2100, k.BankKeeper.GetSupply(ctx, ls.ReceiptDenom).Amount.Int64())
}
