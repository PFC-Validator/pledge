package types

import (
	"math/big"
	"regexp"
	"strconv"
	"strings"

	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/pledgeway"
)

// Fixed limits. A price slot with a report for every feed fits into
// MaxSlotBytes.
const (
	MaxFeeds     = 8
	MaxSlotBytes = 1024
	SlotVersion  = 1

	maxFeedID   = 32
	maxAsset    = 128
	maxSource   = 128
	maxDecimals = 18
	// maxSeconds and maxBlocks bound ages and delays.
	maxSeconds = 1 << 24
	maxBlocks  = 1 << 24
	// maxStaleBlocks bounds how long a real price counts after a third of the
	// power stopped reporting. With blocks of 5 seconds it is 100 seconds.
	maxStaleBlocks = 20
	// minAheadSeconds covers the time from a proposal to the precommits. With
	// less, a feed whose readers are quick would never have a price.
	minAheadSeconds = 3

	// maxHiddenMove is what perpetual markets with a maintenance margin of 5%
	// have left above their full margin, basis and funding.
	defaultHiddenMove = 50
	maxHiddenMove     = 75
	bps               = 10_000

	ceilPageSize = 1000
)

// maxValue bounds every price, so that nothing computed from one overflows.
var maxValue = sdkmath.NewIntFromBigInt(new(big.Int).Lsh(big.NewInt(1), 128))

func invalid(format string, args ...any) error {
	return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, format, args...)
}

// DefaultParams keep about a week of history.
func DefaultParams() Params { return Params{HistoryBlocks: 100_000, MaxPageSize: 100} }

// Validate checks the limits.
func (p Params) Validate() error {
	if p.HistoryBlocks == 0 || p.HistoryBlocks > maxBlocks {
		return invalid("history_blocks must be 1 to %d", maxBlocks)
	}
	if p.MaxPageSize == 0 || p.MaxPageSize > ceilPageSize {
		return invalid("max_page_size must be 1 to %d", ceilPageSize)
	}
	return nil
}

// Validate checks a feed's configuration.
func (f Feed) Validate() error {
	if err := pledgeway.ValidateID(f.Id, maxFeedID); err != nil {
		return err
	}
	for _, t := range []struct {
		name, value string
		max         int
	}{{"base", f.Base, maxAsset}, {"quote", f.Quote, maxAsset}, {"source", f.Source, maxSource}} {
		if t.value == "" || len(t.value) > t.max || strings.TrimSpace(t.value) != t.value {
			return invalid("%s of feed %s must be 1 to %d characters without outer spaces", t.name, f.Id, t.max)
		}
	}
	if f.Base == f.Quote {
		return invalid("feed %s prices %s in itself", f.Id, f.Base)
	}
	if f.Version == 0 || f.Decimals > maxDecimals || f.ActivationHeight < 0 {
		return invalid("feed %s needs a version, at most %d decimals and no negative height", f.Id, maxDecimals)
	}
	if f.MinValue.IsNil() || f.MaxValue.IsNil() || !f.MinValue.IsPositive() || f.MaxValue.LT(f.MinValue) || f.MaxValue.GT(maxValue) {
		return invalid("feed %s needs 0 < min_value <= max_value <= 2^128", f.Id)
	}
	for _, l := range []struct {
		name  string
		value uint32
		min   uint32
	}{
		{"max_age_seconds", f.MaxAgeSeconds, 1}, {"max_ahead_seconds", f.MaxAheadSeconds, minAheadSeconds},
		{"stale_after_seconds", f.StaleAfterSeconds, 1},
	} {
		if l.value < l.min || l.value > maxSeconds {
			return invalid("%s of feed %s must be %d to %d", l.name, f.Id, l.min, maxSeconds)
		}
	}
	if most := f.maxStaleBlocks(); f.StaleAfterBlocks == 0 || f.StaleAfterBlocks > most {
		return invalid("stale_after_blocks of feed %s must be 1 to %d", f.Id, most)
	}
	if f.HiddenMoveBps > maxHiddenMove {
		return invalid("hidden_move_bps of feed %s must be at most %d", f.Id, maxHiddenMove)
	}
	return nil
}

// maxStaleBlocks is the most for stale_after_blocks. No real money depends on a
// simulated feed.
func (f Feed) maxStaleBlocks() uint32 {
	if f.Simulated {
		return maxBlocks
	}
	return maxStaleBlocks
}

// ActiveAt reports whether precommits of a height count.
func (f Feed) ActiveAt(height int64) bool {
	return f.ActivationHeight > 0 && height >= f.ActivationHeight
}

// Check tells whether a report may count in a block at the given time.
func (f Feed) Check(r Report, blockTime int64) error {
	if r.Feed != f.Id || r.Version != f.Version {
		return invalid("the report is for version %d of %.40q", r.Version, r.Feed)
	}
	if r.Value.IsNil() || r.Value.LT(f.MinValue) || r.Value.GT(f.MaxValue) {
		return invalid("the value is outside the bounds of feed %s", f.Id)
	}
	// ObservedAt is untrusted, so compare without adding to it.
	if r.ObservedAt <= blockTime-int64(f.MaxAgeSeconds) || r.ObservedAt > blockTime+int64(f.MaxAheadSeconds) {
		return invalid("the observation time is outside the window of feed %s", f.Id)
	}
	return nil
}

// Near reports whether another value is so close to the price that it does not
// matter for one block which of them holds.
func (f Feed) Near(p Price, value sdkmath.Int) bool {
	limit := int64(f.HiddenMoveBps)
	if limit == 0 {
		limit = defaultHiddenMove
	}
	return value.Sub(p.Value).Abs().MulRaw(bps).LTE(p.Value.MulRaw(limit))
}

// StateAt tells whether a price may be used. blockTime is zero when the time
// of the height is not known.
func (f Feed) StateAt(p Price, height, blockTime int64) PriceState {
	switch {
	case p.Version != f.Version:
		return PriceState_PRICE_STATE_UNINITIALIZED
	case height < p.AppliedHeight, height-p.AppliedHeight >= int64(f.StaleAfterBlocks),
		blockTime != 0 && blockTime-p.ObservedAt >= int64(f.StaleAfterSeconds):
		return PriceState_PRICE_STATE_STALE
	}
	return PriceState_PRICE_STATE_FRESH
}

var decimalPattern = regexp.MustCompile(`^([0-9]{1,40})(?:\.([0-9]{1,40}))?(?:[eE]([+-]?[0-9]{1,2}))?$`)

// Normalize turns a decimal number into a whole number of 10^-decimals. Digits
// beyond that are cut off, so every validator gets the same result from every
// notation of one price.
func Normalize(price string, decimals uint32) (sdkmath.Int, error) {
	m := decimalPattern.FindStringSubmatch(price)
	if m == nil {
		return sdkmath.Int{}, invalid("price %.80q is not a decimal number", price)
	}
	exponent := int(decimals) - len(m[2])
	if m[3] != "" {
		e, err := strconv.Atoi(m[3])
		if err != nil {
			return sdkmath.Int{}, err
		}
		exponent += e
	}
	value, _ := new(big.Int).SetString(m[1]+m[2], 10)
	scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(max(exponent, -exponent))), nil)
	if exponent >= 0 {
		value.Mul(value, scale)
	} else {
		value.Quo(value, scale)
	}
	if value.Sign() <= 0 || value.Cmp(maxValue.BigInt()) > 0 {
		return sdkmath.Int{}, invalid("price %.80q is zero or too large", price)
	}
	return sdkmath.NewIntFromBigInt(value), nil
}

// DecodeSlot decodes one validator's reports.
func DecodeSlot(b []byte) ([]Report, error) {
	var s PriceSlot
	if len(b) > MaxSlotBytes {
		return nil, errorsmod.Wrapf(pledgeway.ErrLimit, "a price slot of %d bytes is over %d", len(b), MaxSlotBytes)
	}
	if err := pledgeway.DecodeCanonical(b, &s); err != nil {
		return nil, err
	}
	if len(s.Reports) > MaxFeeds {
		return nil, errorsmod.Wrapf(pledgeway.ErrLimit, "a price slot has at most %d reports", MaxFeeds)
	}
	for i := 1; i < len(s.Reports); i++ {
		if s.Reports[i].Feed <= s.Reports[i-1].Feed {
			return nil, invalid("the reports are repeated or out of order")
		}
	}
	return s.Reports, nil
}
