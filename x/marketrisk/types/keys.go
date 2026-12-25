// Package types holds the market risk module's state, messages and limits.
package types

import (
	"math/big"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
)

const (
	ModuleName = "marketrisk"
	StoreKey   = ModuleName
	// ModuleVersion is written to every event.
	ModuleVersion = "1"

	// BasisPoints is one, in hundredths of a percent.
	BasisPoints = 10_000
	// MinCloseFactorBps and MinPartialPart keep a market from selling a failing
	// position in crumbs, which would take blocks and protect nobody.
	MinCloseFactorBps = 1_000
	MinPartialPart    = 10
	// MaxSeconds bounds a duration, so that sums of times cannot overflow.
	MaxSeconds = 10 * 365 * 24 * 3600
	// MaxTime bounds a consensus time.
	MaxTime = int64(1) << 40
	// MaxFactor bounds both halves of a corporate action.
	MaxFactor = 1_000_000
)

// Actions. A market's scope in x/operationalrisk, "market/<id>", has to list
// each of them with the states that permit it. What only lowers risk and pays
// nothing out is not an action: a deposit, a repayment and a top-up always
// work.
const (
	// ActionBorrow and ActionWithdrawMargin add risk. A budget of a borrow is
	// in the debt's denom.
	ActionBorrow         = "market.borrow"
	ActionWithdrawMargin = "market.withdraw_margin"
	// ActionLiquidate can have a budget in the collateral's denom, to record what
	// is sold, also beyond its capacity, and to trip on it. It stops no sale:
	// whoever has failing loans of that size could keep the others waiting, at the
	// lender's expense.
	ActionLiquidate = "market.liquidate"
	// ActionExit pays out what nobody owes anything against.
	ActionExit = "market.exit"
	// ActionRedeem pays the lender.
	ActionRedeem = "market.redeem"
	// ActionSettle settles a position at the final price.
	ActionSettle = "market.settle"
)

// ActionPayout is what x/policy is asked about a payment that the other
// actions do not cover.
const ActionPayout = "market.payout"

// Signals that Observe reports, if the scope has them. Their schema version is
// 1 and their unit is SignalUnit.
const (
	// SignalPrice is the reference price times 10^18.
	SignalPrice = "price"
	// SignalCustodyGap is how much custody is short of the records.
	SignalCustodyGap = "custody_gap"
	// SignalDeficit is the market's uncovered loss.
	SignalDeficit = "deficit"
	SignalUnit    = "base"
)

// Reasons why new exposure is refused, besides those of a price or a scope.
const (
	ReasonDeficit   = "market_deficit"
	ReasonImpaired  = "market_impaired"
	ReasonLifecycle = "market_closing"
	ReasonRepeated  = "liquidation_repeated"
)

// MaxUnits bounds both halves of a market's priced units.
var MaxUnits = sdkmath.NewIntFromBigInt(new(big.Int).Lsh(big.NewInt(1), 64))

var (
	ParamsKey       = collections.NewPrefix(1)
	MarketsKey      = collections.NewPrefix(2)
	ConfigsKey      = collections.NewPrefix(3)
	PendingKey      = collections.NewPrefix(4)
	PositionsKey    = collections.NewPrefix(5)
	LiquidationsKey = collections.NewPrefix(6)
	EventsKey       = collections.NewPrefix(7)
	OpenEventsKey   = collections.NewPrefix(8)
	DueKey          = collections.NewPrefix(9)
	OperationsKey   = collections.NewPrefix(10)
)

func invalid(format string, args ...any) error {
	return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, format, args...)
}
