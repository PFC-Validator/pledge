package app

import (
	"testing"

	"cosmossdk.io/log/v2"
	"cosmossdk.io/math"
	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	dbm "github.com/cosmos/cosmos-db"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"

	marketrisktypes "github.com/terra-money/core/v2/x/marketrisk/types"
	perpetualstypes "github.com/terra-money/core/v2/x/perpetuals/types"
)

// The lane compares liquidations by what they close: the value of the lots, or
// the debt that is gone.
func TestWhatALiquidationCloses(t *testing.T) {
	app := NewTerraApp(log.NewNopLogger(), dbm.NewMemDB(), nil, true, nil, t.TempDir(), 0, MakeEncodingConfig(), simtestutil.EmptyAppOptions{}, wasmtypes.DefaultNodeConfig())
	t.Cleanup(func() { require.NoError(t, app.Close()) })
	ctx := app.NewUncachedContext(false, cmtproto.Header{})
	perpetual := perpetualstypes.Market{Id: "perp", Terms: perpetualstypes.Terms{QuoteDenom: "uusd", Tick: math.NewInt(10)}}
	require.NoError(t, app.Keepers.PerpetualsKeeper.Markets.Set(ctx, "perp", perpetual))
	loans := marketrisktypes.Market{Id: "loans", Terms: marketrisktypes.Terms{DebtDenom: "ueur"}}
	require.NoError(t, app.Keepers.MarketRiskKeeper.Markets.Set(ctx, "loans", loans))
	closed := func(msg sdk.Msg, res proto.Message) (string, error) {
		packed, err := codectypes.NewAnyWithValue(res)
		require.NoError(t, err)
		coin, err := app.closed(ctx, msg, &sdk.Result{MsgResponses: []*codectypes.Any{packed}})
		return coin.String(), err
	}

	got, err := closed(&perpetualstypes.MsgLiquidate{Market: "perp"}, &perpetualstypes.MsgLiquidateResponse{Liquidation: perpetualstypes.Liquidation{Lots: 7, Price: 100}})
	require.NoError(t, err)
	require.Equal(t, "7000uusd", got)
	got, err = closed(&marketrisktypes.MsgLiquidate{Market: "loans"}, &marketrisktypes.MsgLiquidateResponse{Repaid: math.NewInt(30), Deficit: math.NewInt(4)})
	require.NoError(t, err)
	require.Equal(t, "34ueur", got)
	_, err = closed(&banktypes.MsgSend{}, &banktypes.MsgSendResponse{})
	require.Error(t, err)
}
