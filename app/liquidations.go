package app

import (
	"context"

	"cosmossdk.io/collections"
	abcitypes "github.com/cometbft/cometbft/abci/types"
	servertypes "github.com/cosmos/cosmos-sdk/server/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/spf13/cast"

	"github.com/terra-money/core/v2/app/lane"
)

func newLane(app *TerraApp, decode sdk.TxDecoder, ante sdk.AnteHandler, appOpts servertypes.AppOptions) *lane.Lane {
	options := lane.Options{
		Decode: decode, Ante: ante, Handler: app.MsgServiceRouter().Handler,
		Sequence: func(ctx sdk.Context, address sdk.AccAddress) uint64 {
			sequence, err := app.Keepers.AccountKeeper.GetSequence(ctx, address)
			if err != nil {
				return 0 // an account that does not exist yet
			}
			return sequence
		},
		Markets: func(ctx sdk.Context) bool {
			return some(ctx, app.Keepers.PerpetualsKeeper.Markets) || some(ctx, app.Keepers.MarketRiskKeeper.Markets)
		},
	}
	// Only when CometBFT checks its mempool again after every block does the
	// application know how full it is.
	if cast.ToBool(appOpts.Get("mempool.recheck")) {
		options.Places = cast.ToInt64(appOpts.Get("mempool.size"))
		options.Bytes = cast.ToInt64(appOpts.Get("mempool.max_txs_bytes"))
	}
	return lane.New(options)
}

func some[V any](ctx context.Context, m collections.Map[string, V]) bool {
	it, err := m.Iterate(ctx, nil)
	if err != nil {
		return false
	}
	defer it.Close()
	return it.Valid()
}

// CheckTx implements types.Application. The lane sees what enters the mempool.
func (app *TerraApp) CheckTx(req *abcitypes.RequestCheckTx) (*abcitypes.ResponseCheckTx, error) {
	return app.liquidations.CheckTx(app.GetContextForCheckTx, req, app.BaseApp.CheckTx)
}

// FinalizeBlock implements types.Application.
func (app *TerraApp) FinalizeBlock(req *abcitypes.RequestFinalizeBlock) (*abcitypes.ResponseFinalizeBlock, error) {
	app.liquidations.Decided(req.Txs)
	return app.BaseApp.FinalizeBlock(req)
}

// Commit implements types.Application.
func (app *TerraApp) Commit() (*abcitypes.ResponseCommit, error) {
	res, err := app.BaseApp.Commit()
	app.liquidations.Committed()
	return res, err
}
