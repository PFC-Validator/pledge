package custom_queriers

import (
	wasmkeeper "github.com/CosmWasm/wasmd/x/wasm/keeper"
	"github.com/cosmos/gogoproto/proto"

	liquidstakingtypes "github.com/terra-money/core/v2/x/liquidstaking/types"
	marketdatatypes "github.com/terra-money/core/v2/x/marketdata/types"
)

// LiquidStakingPoolPath is the query that gives contracts the xLUNA rate:
// backing, supply and rate = backing / supply.
const LiquidStakingPoolPath = "/phoenix.liquidstaking.v1.Query/Pool"

const (
	LiquidStakingRatePath          = "/phoenix.liquidstaking.v1.Query/ExchangeRate"
	LiquidStakingCommittedRatePath = "/phoenix.liquidstaking.v1.Query/CommittedExchangeRate"
	LiquidStakingSnapshotPath      = "/phoenix.liquidstaking.v1.Query/WasmSnapshot"
	LiquidStakingPreviewPath       = "/phoenix.liquidstaking.v1.Query/DepositPreview"
)

// AcceptedQueries lists the gRPC query paths contracts may call through
// QueryRequest::Stargate (response as JSON) and QueryRequest::Grpc
// (response as protobuf). wasmd rejects every other path.
//
// The handler runs on the contract's own context, so every entry must be
// read-only, deterministic and gas-metered. Adding or removing an entry
// changes contract results and is consensus-breaking: it ships only in an
// upgrade binary.
func AcceptedQueries() wasmkeeper.AcceptedQueries {
	return wasmkeeper.AcceptedQueries{
		"/pledge.marketdata.v1.Query/Asset":            func() proto.Message { return &marketdatatypes.QueryAssetResponse{} },
		"/pledge.marketdata.v1.Query/AssetByReference": func() proto.Message { return &marketdatatypes.QueryAssetResponse{} },
		"/pledge.marketdata.v1.Query/Observation":      func() proto.Message { return &marketdatatypes.QueryObservationResponse{} },
		"/pledge.marketdata.v1.Query/Quote":            func() proto.Message { return &marketdatatypes.QueryQuoteResponse{} },
		LiquidStakingRatePath:                          func() proto.Message { return &liquidstakingtypes.QueryExchangeRateResponse{} },
		LiquidStakingCommittedRatePath:                 func() proto.Message { return &liquidstakingtypes.QueryCommittedExchangeRateResponse{} },
		LiquidStakingSnapshotPath:                      func() proto.Message { return &liquidstakingtypes.QueryWasmSnapshotResponse{} },
		LiquidStakingPreviewPath:                       func() proto.Message { return &liquidstakingtypes.QueryDepositPreviewResponse{} },
		LiquidStakingPoolPath:                          func() proto.Message { return &liquidstakingtypes.QueryPoolResponse{} },
	}
}
