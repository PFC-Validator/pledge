// Package types holds the pool guard's state, messages and limits.
package types

import (
	"math/big"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/poolguard/curve"
)

const (
	ModuleName = "poolguard"
	StoreKey   = ModuleName
	// ModuleVersion is written to every event.
	ModuleVersion = "1"

	// BasisPoints is one, in hundredths of a percent.
	BasisPoints = 10_000
	// MaxHalfTimeSeconds and MaxPriceAgeSeconds bound durations.
	MaxHalfTimeSeconds = 7 * 24 * 3600
	MaxPriceAgeSeconds = 30 * 24 * 3600
)

// Actions. A pool's scope in x/operationalrisk, "pool/<id>", has to list each
// of them with the states that permit it.
const (
	// The first three take from the reserves at the pool's price. They need a
	// budget in the denom that leaves, and one budget for all three makes the
	// limit hold however an extraction is split.
	ActionSwap         = "pool.swap"
	ActionAddOneSided  = "pool.add_one_sided"
	ActionExitOneSided = "pool.exit_one_sided"
	// ActionAdd is an addition in proportion.
	ActionAdd = "pool.add_balanced"
	// ActionExit and ActionClaimFees pay what belongs to the shares.
	ActionExit      = "pool.exit_proportional"
	ActionClaimFees = "pool.claim_fees"
)

// Actions lists every action.
var Actions = []string{ActionSwap, ActionAddOneSided, ActionExitOneSided, ActionAdd, ActionExit, ActionClaimFees}

// Signals that Observe reports, if the scope has them. Their schema version is
// 1. A divergence trigger can compare the two prices.
const (
	SignalPoolPrice      = "pool_price"
	SignalReferencePrice = "reference_price"
	PriceUnit            = "e18"
	// SignalReserveGap is the largest part of a denom's records that custody
	// does not have.
	SignalReserveGap = "reserve_gap"
	GapUnit          = "bps"
)

// Reasons why a pool refuses a trade, besides those of a price or a scope.
const (
	ReasonReserveGap  = "reserve_gap"
	ReasonFloor       = "reserve_floor"
	ReasonOutflow     = "operation_outflow"
	ReasonPriceMove   = "price_move"
	ReasonDivergence  = "reference_divergence"
	ReasonBudget      = "extraction_budget_missing"
	ReasonInvariant   = "curve_invariant"
	ReasonGuardChange = "guard_version"
)

// IndexUnit scales the fees for each share.
var IndexUnit = sdkmath.NewIntFromBigInt(new(big.Int).Lsh(big.NewInt(1), 96))

// Unit is one, for prices.
var Unit = sdkmath.NewIntFromBigInt(curve.Unit)

var (
	ParamsKey     = collections.NewPrefix(1)
	PoolsKey      = collections.NewPrefix(2)
	GuardsKey     = collections.NewPrefix(3)
	PendingKey    = collections.NewPrefix(4)
	SharesKey     = collections.NewPrefix(5)
	ReceiptsKey   = collections.NewPrefix(6)
	DueKey        = collections.NewPrefix(7)
	OperationsKey = collections.NewPrefix(8)
)

func invalid(format string, args ...any) error {
	return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, format, args...)
}
