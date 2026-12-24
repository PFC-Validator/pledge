package types

import (
	"math/big"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
)

const (
	// ModuleName is the module's name.
	ModuleName = "marketdata"
	// StoreKey is the module's store key.
	StoreKey = ModuleName
)

// Store prefixes.
var (
	ParamsKey         = collections.NewPrefix(1)
	AssetsKey         = collections.NewPrefix(2)
	SourcesKey        = collections.NewPrefix(3)
	CalendarsKey      = collections.NewPrefix(4)
	HaltsKey          = collections.NewPrefix(5)
	PinsKey           = collections.NewPrefix(6)
	SimulatedPoolsKey = collections.NewPrefix(7)
)

// Limits that need no parameter.
const (
	MaxIDLength = 64
	MaxText     = 256
	MaxClaims   = 16
	MaxLineage  = 16
	MaxDecimals = 36
	MaxSessions = 32
	MaxClosures = 400
	// DepthLimit is the most that Params.MaxDepth can be.
	DepthLimit = 8
	// MaxScale is the largest exponent of a price between smallest units.
	MaxScale = 36
	Bps      = 10_000
	week     = 7 * 24 * 60 * 60
)

// Reason codes. Clients match on them, so they never change.
const (
	ReasonHalted             = "halted"
	ReasonSessionClosed      = "session_closed"
	ReasonUninitialized      = "uninitialized"
	ReasonRetired            = "source_retired"
	ReasonInputMissing       = "input_missing"
	ReasonInputVersion       = "input_version_changed"
	ReasonInputUnderlying    = "underlying_unusable"
	ReasonComparisonUnusable = "comparison_unusable"
	ReasonTooDeep            = "dependency_too_deep"
	ReasonOverflow           = "value_out_of_range"
	ReasonStale              = "stale"
	ReasonOutOfBand          = "out_of_band"
	ReasonDivergent          = "divergent"
	ReasonInsufficientDepth  = "insufficient_depth"
	ReasonShadow             = "shadow"
	ReasonSimulated          = "simulated"
	ReasonTooOldForCaller    = "older_than_the_caller_allows"
)

// MaxAmount is the largest value or amount.
var MaxAmount = sdkmath.NewIntFromBigInt(new(big.Int).Lsh(big.NewInt(1), 128))

// RateProvider is a committed redemption rate that the application wires in.
type RateProvider interface {
	// Rate returns how many whole units of the underlying one whole unit of the
	// receipt is redeemed for. It returns pledgeway.ErrNotFound before the
	// first commit, and reads committed state only.
	Rate(ctx sdk.Context, subject string) (Rate, error)
}

// Rate is Value / 10^Decimals, as it was committed at Height.
type Rate struct {
	Value     sdkmath.Int
	Decimals  uint32
	Height    int64
	Simulated bool
}

// QuoteProvider is a venue that the application wires in. It answers from
// committed state and changes nothing.
type QuoteProvider interface {
	// Quote returns pledgeway.ErrNotFound for an unknown pool or pair, and
	// pledgeway.ErrInsufficient when it cannot fill the size at all.
	Quote(ctx sdk.Context, pool string, sellBase bool, amountIn sdkmath.Int) (VenueQuote, error)
}

// VenueQuote is a venue's answer.
type VenueQuote struct {
	// Fee is the part of the input that the venue keeps, and Out what the rest
	// brings. Marginal is what the rest would bring at the price of the
	// smallest trade.
	Fee, Out, Marginal sdkmath.Int
	Simulated          bool
}

func invalid(format string, args ...any) error {
	return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, format, args...)
}

func inRange(v sdkmath.Int) bool { return !v.IsNil() && !v.IsNegative() && v.LTE(MaxAmount) }

// DefaultParams returns the parameters of a new chain.
func DefaultParams() Params { return Params{MaxPageSize: 100, MaxDepth: 4} }

// Validate checks the limits.
func (p Params) Validate() error {
	if p.MaxPageSize == 0 || p.MaxPageSize > 1000 || p.MaxDepth == 0 || p.MaxDepth > DepthLimit {
		return invalid("max_page_size is 1 to 1000 and max_depth 1 to %d", DepthLimit)
	}
	return nil
}
