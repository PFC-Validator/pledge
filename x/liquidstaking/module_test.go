package liquidstaking_test

import (
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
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
	require.ErrorContains(t, err, "immutable")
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
