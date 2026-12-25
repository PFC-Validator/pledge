// Package types holds the perpetuals module's state, messages and limits, and
// the arithmetic of positions, funding and losses.
package types

import (
	"math/big"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
)

const (
	ModuleName = "perpetuals"
	StoreKey   = ModuleName
	// ModuleVersion is written to every event.
	ModuleVersion = "1"

	// BasisPoints is one, in hundredths of a percent.
	BasisPoints = 10_000
	// MaxLots bounds a market's open lots and MaxPrice a price in ticks. With
	// MaxTick they keep every product far below 2^255.
	MaxLots  = 1 << 48
	MaxPrice = 1 << 48
	// MaxSeconds bounds a duration, so that sums of times cannot overflow.
	MaxSeconds = 10 * 365 * 24 * 3600
	// MaxTime bounds a consensus time.
	MaxTime = int64(1) << 40
	// MaxFillID leaves room for the prefix that tells a match from a
	// liquidation in x/intents.
	MaxFillID = 60
	// MaxVolumeBps bounds the volume floor of a window. Raising the floor by
	// opening lots then moves less than the fee for opening them.
	MaxVolumeBps = 2_500
	// MinCloseFactorBps is the least part of a position that one liquidation
	// may close.
	MinCloseFactorBps = 1_000
	// ContractPrefix and a market's ID are the denom of its orders.
	ContractPrefix = "perp/"
)

// Actions. A market's scope in x/operationalrisk, "market/<id>", has to list
// each of them with the states that permit it. A deposit, a cancellation and
// a settlement of losses are not actions: they always work.
const (
	// ActionOpen is a fill in which a side adds to a position. Its amount is
	// the fill's value in the quote denom. x/policy is asked about each such
	// side in the market's scope.
	ActionOpen = "perpetuals.open"
	// ActionReduce is a fill in which both sides only close.
	ActionReduce = "perpetuals.reduce"
	// ActionLiquidate has the liquidated value as its amount, so that a budget
	// is the market's throughput.
	ActionLiquidate = "perpetuals.liquidate"
	// ActionWithdrawMargin lowers the margin of an open position.
	ActionWithdrawMargin = "perpetuals.withdraw_margin"
	// ActionExit pays out what backs no position.
	ActionExit = "perpetuals.exit"
)

// Reasons for a refusal, a skipped window or the end of a market, besides
// those of a price or a scope. Clients match on them, so they never change.
const (
	ReasonLifecycle      = "market_not_active"
	ReasonMarkUnreliable = "mark_unreliable"
	ReasonNoRecentTrade  = "no_recent_trade"
	ReasonInsuranceLow   = "insurance_low"
	ReasonWindowMissed   = "window_missed"
	ReasonVolumeLow      = "volume_low"
	ReasonDeficit        = "deficit"
	ReasonAuthority      = "authority"
)

var (
	// MaxTick bounds the value of one tick for one lot.
	MaxTick = sdkmath.NewIntFromBigInt(new(big.Int).Lsh(big.NewInt(1), 64))
	// carryScale is how finely funding that is less than a unit is carried.
	carryScale = sdkmath.NewInt(1_000_000_000_000)
)

var (
	ParamsKey       = collections.NewPrefix(1)
	MarketsKey      = collections.NewPrefix(2)
	ConfigsKey      = collections.NewPrefix(3)
	PendingKey      = collections.NewPrefix(4)
	ConfigDueKey    = collections.NewPrefix(5)
	PositionsKey    = collections.NewPrefix(6)
	OpenKey         = collections.NewPrefix(7)
	OrdersKey       = collections.NewPrefix(8)
	FillsKey        = collections.NewPrefix(9)
	EpochsKey       = collections.NewPrefix(10)
	LiquidationsKey = collections.NewPrefix(11)
	CancelMarksKey  = collections.NewPrefix(12)
	DueKey          = collections.NewPrefix(13)
	DueTimesKey     = collections.NewPrefix(14)
	OperationsKey   = collections.NewPrefix(16)
)

func invalid(format string, args ...any) error {
	return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, format, args...)
}
