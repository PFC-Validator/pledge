package liquidity_test

import (
	"encoding/json"
	"testing"

	"github.com/cosmos/cosmos-sdk/codec"
	codectestutil "github.com/cosmos/cosmos-sdk/codec/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/liquidity"
	"github.com/terra-money/core/v2/x/liquidity/types"
)

func TestModuleBasics(t *testing.T) {
	m := liquidity.AppModuleBasic{}
	registry := codectestutil.CodecOptions{}.NewInterfaceRegistry()
	m.RegisterInterfaces(registry)
	require.NoError(t, registry.SigningContext().Validate())
	require.NotPanics(t, func() { m.RegisterLegacyAminoCodec(codec.NewLegacyAmino()) })
	_, err := registry.Resolve(sdk.MsgTypeURL(&types.MsgTick{}))
	require.NoError(t, err)

	cdc := codec.NewProtoCodec(registry)
	require.NoError(t, m.ValidateGenesis(cdc, nil, m.DefaultGenesis(cdc)))
	require.Error(t, m.ValidateGenesis(cdc, nil, json.RawMessage(`{"params":{}}`)))
	require.Error(t, m.ValidateGenesis(cdc, nil, json.RawMessage(`{`)))
	require.Equal(t, types.ModuleName, m.Name())
}
