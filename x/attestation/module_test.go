package attestation_test

import (
	"testing"

	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/module"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/attestation"
	"github.com/terra-money/core/v2/x/attestation/types"
)

func TestModuleRegistersItsServices(t *testing.T) {
	registry := codectypes.NewInterfaceRegistry()
	cdc := codec.NewProtoCodec(registry)
	m := attestation.NewAppModule(nil)
	m.RegisterInterfaces(registry)
	m.RegisterLegacyAminoCodec(codec.NewLegacyAmino())
	require.NoError(t, m.ValidateGenesis(cdc, nil, m.DefaultGenesis(cdc)))

	router := baseapp.NewMsgServiceRouter()
	router.SetInterfaceRegistry(registry)
	queries := baseapp.NewGRPCQueryRouter()
	queries.SetInterfaceRegistry(registry)
	m.RegisterServices(module.NewConfigurator(cdc, router, queries))
	for _, msg := range []sdk.Msg{
		&types.MsgRegisterIssuer{}, &types.MsgRotateKey{}, &types.MsgReportKey{},
		&types.MsgSubmitAttestation{}, &types.MsgRevoke{}, &types.MsgUpdateParams{},
	} {
		require.NotNil(t, router.Handler(msg), sdk.MsgTypeURL(msg))
	}
	require.NotNil(t, queries.Route("/pledge.attestation.v1.Query/VerifyAt"))
}
