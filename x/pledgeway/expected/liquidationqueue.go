package expected

import (
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	liquidationqueue "github.com/terra-money/core/v2/x/liquidationqueue/types"
)

// LiquidationQueue is one module's handle on x/liquidationqueue. The keeper
// makes it for a named module, so a request never says who is calling. Only
// the module that a queue's terms name can fill it.
type LiquidationQueue interface {
	// GetQueue returns a queue, or pledgeway.ErrNotFound.
	GetQueue(ctx sdk.Context, id string) (liquidationqueue.Queue, error)
	// Quote answers what Fill would do now, and changes nothing. It is not an
	// error when the queue can buy less than was asked, or nothing.
	Quote(ctx sdk.Context, req LiquidationSale) (liquidationqueue.Fill, error)
	// Fill sells collateral to the active bids, from the smallest discount up.
	// It asks deliver to send exactly the sold amount to the queue's custody,
	// pays the liquidator's fee, and sends the rest of the proceeds to
	// ProceedsTo. A liquidation ID works once.
	Fill(ctx sdk.Context, req LiquidationSale, deliver CollateralDelivery) (liquidationqueue.Fill, error)
}

// CollateralDelivery moves collateral out of the seller's custody. The queue
// cannot take it, and checks that it arrived.
type CollateralDelivery func(ctx sdk.Context, to sdk.AccAddress, collateral sdk.Coin) error

// LiquidationSale is one sale to a queue.
type LiquidationSale struct {
	Queue  string
	Market string
	// Liquidation is the market's own ID, never used before in this queue.
	Liquidation string
	// The price of one base unit of collateral is PriceNum / PriceDen base
	// units of the settlement asset. The market has judged it usable.
	PriceNum sdkmath.Int
	PriceDen sdkmath.Int
	// MaxCollateral is the most that may be sold.
	MaxCollateral sdkmath.Int
	// Target is what the market wants to receive after the fees. The sale stops
	// at the first whole unit of collateral that reaches it.
	Target         sdkmath.Int
	MaxDiscountBps uint32
	Liquidator     string
	ProceedsTo     sdk.AccAddress
}
