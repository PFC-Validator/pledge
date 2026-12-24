package market

import (
	"errors"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/exact"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

// Reason codes for a price that cannot be used. Clients match on them, so
// they never change.
const (
	ReasonPriceMissing  = "price_missing"
	ReasonPriceStale    = "price_stale"
	ReasonPriceDisputed = "price_disputed"
	ReasonPriceInvalid  = "price_invalid"
)

// MaxScale is the largest exponent of a price.
const MaxScale = 36

// Price reads the reference price of base in quote, and refuses one that is
// missing, disputed, older than maxAge seconds, observed before notBefore, or
// from the future. The refusal is ErrHeld with a reason, because a new
// observation can end it.
func Price(ctx sdk.Context, prices expected.ReferencePrices, base, quote string, maxAge, notBefore int64) (expected.ReferencePrice, error) {
	unusable := func(code, detail string) (expected.ReferencePrice, error) {
		return expected.ReferencePrice{}, pledgeway.WithReasons(errorsmod.Wrapf(pledgeway.ErrHeld, "%s: the price of %s in %s %s", code, base, quote, detail), code)
	}
	p, err := prices.ReferencePrice(ctx, base, quote)
	switch {
	case errors.Is(err, pledgeway.ErrNotFound):
		return unusable(ReasonPriceMissing, "is missing")
	case errors.Is(err, pledgeway.ErrHeld):
		return unusable(ReasonPriceDisputed, "may not be used: "+err.Error())
	case err != nil:
		return expected.ReferencePrice{}, err
	}
	now := ctx.BlockTime().Unix()
	switch {
	case !exact.Positive(p.Mantissa) || p.Scale > MaxScale || p.ObservedUnixTime > now:
		return unusable(ReasonPriceInvalid, "is not a positive price of the past")
	case p.ObservedUnixTime < notBefore || now-p.ObservedUnixTime > maxAge:
		return unusable(ReasonPriceStale, "is too old")
	}
	return p, nil
}
