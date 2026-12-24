package expected

import (
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	marketdata "github.com/terra-money/core/v2/x/marketdata/types"
	priceoracle "github.com/terra-money/core/v2/x/priceoracle/types"
)

// PriceOracle is x/priceoracle.
type PriceOracle interface {
	// Price returns the last accepted price of a feed and whether it may be
	// used. It returns pledgeway.ErrNotFound for an unknown feed. The caller
	// also refuses a price that is simulated or shadow.
	Price(ctx sdk.Context, feed string) (priceoracle.Price, priceoracle.PriceState, error)
}

// MarketData is x/marketdata.
type MarketData interface {
	ReferencePrices
	// VerifyAsset returns the asset that a signed binding means, when it is
	// also the given bank denom or contract of this chain. A mismatch is
	// Terminal.
	VerifyAsset(ctx sdk.Context, binding marketdata.AssetBinding, kind marketdata.AssetKind, reference string) (marketdata.Asset, error)
	// Observe returns a source's value and status, whatever the status is. It
	// is for display and for callers that decide by the status.
	Observe(ctx sdk.Context, source marketdata.Ref) (marketdata.Observation, error)
	// RequireValue is for whatever moves money. It returns pledgeway.ErrHeld
	// with reason codes unless the value is valid, not a shadow, not simulated
	// and, for a maxAge above zero, at most that many seconds old.
	RequireValue(ctx sdk.Context, source marketdata.Ref, maxAge int64) (marketdata.Observation, error)
	// Quote asks a venue about an exact size. RequireQuote refuses one that may
	// not be used, as RequireValue does. Neither changes anything, and the
	// caller still checks the amounts of the trade itself.
	Quote(ctx sdk.Context, source marketdata.Ref, sellBase bool, amountIn sdkmath.Int) (marketdata.Quote, error)
	RequireQuote(ctx sdk.Context, source marketdata.Ref, sellBase bool, amountIn sdkmath.Int) (marketdata.Quote, error)
}
