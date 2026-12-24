package types

import (
	"math"
	"math/big"
	"slices"

	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/pledgeway"
)

// Bps is the whole of a rate or of a fee's shares.
const Bps = 10_000

// Fixed limits.
const (
	// MaxIDLength bounds operations, fills and instances.
	MaxIDLength = 160

	maxReference = 256
	maxDenoms    = 16
	maxShares    = 8
	ceilRules    = 1000
	ceilPageSize = 1000
	maxNotice    = 1 << 32
	maxHeight    = math.MaxInt64 / 4
)

// MaxAmount bounds every amount from outside, so that no sum or product here
// can overflow.
var MaxAmount = sdkmath.NewIntFromBigInt(new(big.Int).Lsh(big.NewInt(1), 128))

func invalid(format string, args ...any) error {
	return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, format, args...)
}

// CheckAmount accepts zero to MaxAmount.
func CheckAmount(field string, amount sdkmath.Int) error {
	if amount.IsNil() || amount.IsNegative() || amount.GT(MaxAmount) {
		return invalid("%s must be from 0 to 2^128", field)
	}
	return nil
}

func checkCoin(field string, c sdk.Coin) error {
	if err := sdk.ValidateDenom(c.Denom); err != nil {
		return invalid("%s: %v", field, err)
	}
	return CheckAmount(field, c.Amount)
}

// DefaultParams have no guardian.
func DefaultParams() Params { return Params{MaxRules: 200, MaxPageSize: 100, NoticeBlocks: 100} }

// Validate checks the limits.
func (p Params) Validate() error {
	if p.MaxRules == 0 || p.MaxRules > ceilRules {
		return invalid("max_rules must be 1 to %d", ceilRules)
	}
	if p.MaxPageSize == 0 || p.MaxPageSize > ceilPageSize {
		return invalid("max_page_size must be 1 to %d", ceilPageSize)
	}
	if p.NoticeBlocks == 0 || p.NoticeBlocks > maxNotice {
		return invalid("notice_blocks must be 1 to %d", uint64(maxNotice))
	}
	if p.Guardian != "" {
		if _, err := pledgeway.Address("guardian", p.Guardian); err != nil {
			return err
		}
	}
	return nil
}

// Validate checks a rule against the catalogue.
func (r Rule) Validate() error {
	action, ok := FindAction(r.Module, r.Action)
	if !ok {
		return invalid("module %.40q has no action %.40q", r.Module, r.Action)
	}
	if r.Instance != "" {
		if err := ValidateInstance(r.Instance); err != nil {
			return err
		}
	}
	if r.Formula != Formula_FORMULA_ZERO && !slices.Contains(action.Formulas, r.Formula) {
		return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "%s.%s cannot be priced with %s", r.Module, r.Action, r.Formula)
	}
	if (r.Formula == share) != (r.RateBps > 0) || r.RateBps > Bps {
		return invalid("%s.%s: rate_bps must be 1 to %d for a share, and 0 otherwise", r.Module, r.Action, Bps)
	}
	if (r.Formula == share) != (len(r.Denoms) > 0) || len(r.Denoms) > maxDenoms {
		return invalid("%s.%s: a share needs 1 to %d denoms, and nothing else has any", r.Module, r.Action, maxDenoms)
	}
	if (r.Formula == fixed) != (len(r.Fixed) > 0) || len(r.Fixed) > maxDenoms {
		return invalid("%s.%s: a fixed price needs 1 to %d coins, and nothing else has any", r.Module, r.Action, maxDenoms)
	}
	for i, d := range r.Denoms {
		if err := sdk.ValidateDenom(d); err != nil {
			return invalid("%s.%s: %v", r.Module, r.Action, err)
		}
		if i > 0 && d <= r.Denoms[i-1] {
			return invalid("%s.%s: the denoms are repeated or out of order", r.Module, r.Action)
		}
	}
	for i, c := range r.Fixed {
		if err := checkCoin("fixed", c); err != nil {
			return err
		}
		if !c.Amount.IsPositive() || i > 0 && c.Denom <= r.Fixed[i-1].Denom {
			return invalid("%s.%s: the fixed prices are zero, repeated or out of order", r.Module, r.Action)
		}
	}
	return r.validateShares()
}

func (r Rule) validateShares() error {
	if len(r.Shares) == 0 {
		return nil
	}
	if r.Formula == Formula_FORMULA_ZERO || len(r.Shares) > maxShares {
		return invalid("%s.%s: a fee has at most %d shares, and a zero fee has none", r.Module, r.Action, maxShares)
	}
	sum, seen := uint64(0), map[string]bool{}
	for _, s := range r.Shares {
		if s.Destination != "" {
			if _, err := pledgeway.Address("destination", s.Destination); err != nil {
				return err
			}
		}
		if s.Bps == 0 || seen[s.Destination] {
			return invalid("%s.%s: a share is zero or repeated", r.Module, r.Action)
		}
		seen[s.Destination] = true
		sum += uint64(s.Bps)
	}
	if sum != Bps {
		return invalid("%s.%s: the shares add up to %d instead of %d", r.Module, r.Action, sum, Bps)
	}
	return nil
}

// ValidateInstance accepts a name or an object ID, "namespace/name".
func ValidateInstance(instance string) error {
	if pledgeway.Namespace(instance) == instance {
		return pledgeway.ValidateID(instance, MaxIDLength)
	}
	_, _, err := pledgeway.ParseRef(instance, MaxIDLength)
	return err
}

// Validate checks every rule. Rules are in ascending order of module, action
// and instance.
func (s Schedule) Validate() error {
	if s.Revision == 0 || s.Predecessor >= s.Revision {
		return invalid("schedule %d cannot follow %d", s.Revision, s.Predecessor)
	}
	if s.EffectiveHeight <= 0 || s.EffectiveHeight > maxHeight {
		return invalid("the effective height %d is out of range", s.EffectiveHeight)
	}
	if err := checkReference(s.Reference); err != nil {
		return err
	}
	if len(s.Rules) > ceilRules {
		return invalid("a schedule has at most %d rules", ceilRules)
	}
	for i, r := range s.Rules {
		if err := r.Validate(); err != nil {
			return err
		}
		if i > 0 && compareRules(s.Rules[i-1], r) >= 0 {
			return invalid("the rules are repeated or out of order at %s.%s", r.Module, r.Action)
		}
	}
	return nil
}

func checkReference(reference string) error {
	if reference == "" || len(reference) > maxReference {
		return invalid("reference must have 1 to %d characters", maxReference)
	}
	return nil
}

func compareRules(a, b Rule) int {
	return slices.Compare([]string{a.Module, a.Action, a.Instance}, []string{b.Module, b.Action, b.Instance})
}

// Resolve returns the rule for an action: the instance's own, or else the
// module's default, or else a zero rule.
func (s Schedule) Resolve(module, action, instance string) Rule {
	zero := Rule{Module: module, Action: action, Formula: Formula_FORMULA_ZERO}
	for _, name := range []string{instance, ""} {
		want := Rule{Module: module, Action: action, Instance: name}
		if i, ok := slices.BinarySearchFunc(s.Rules, want, compareRules); ok {
			return s.Rules[i]
		}
	}
	return zero
}

// Due returns the fee for everything an operation has settled so far. A
// caller takes off what was paid before, so that the split into fills does
// not matter. feeDenom chooses among fixed prices.
func (r Rule) Due(basis sdk.Coin, feeDenom string) (sdk.Coin, error) {
	switch r.Formula {
	case Formula_FORMULA_ZERO:
		return sdk.Coin{Denom: basis.Denom, Amount: sdkmath.ZeroInt()}, nil
	case Formula_FORMULA_FIXED:
		i := slices.IndexFunc(r.Fixed, func(c sdk.Coin) bool { return c.Denom == feeDenom })
		if i < 0 {
			return sdk.Coin{}, errorsmod.Wrapf(pledgeway.ErrNotAllowed, "%s.%s cannot be paid in %.80q", r.Module, r.Action, feeDenom)
		}
		return r.Fixed[i], nil
	case Formula_FORMULA_SHARE:
		if !slices.Contains(r.Denoms, basis.Denom) || feeDenom != basis.Denom {
			return sdk.Coin{}, errorsmod.Wrapf(pledgeway.ErrNotAllowed, "%s.%s has no price in %.80q, or the fee is in another denom", r.Module, r.Action, basis.Denom)
		}
		return sdk.Coin{Denom: basis.Denom, Amount: basis.Amount.MulRaw(int64(r.RateBps)).QuoRaw(Bps)}, nil
	}
	return sdk.Coin{}, errorsmod.Wrapf(sdkerrors.ErrLogic, "unknown formula %d", r.Formula)
}

// Split returns what each destination gets of a fee. The parts add up to it.
func (r Rule) Split(fee sdkmath.Int) []Credit {
	shares := r.Shares
	if len(shares) == 0 {
		shares = []Share{{Bps: Bps}}
	}
	weights := make([]uint64, len(shares))
	for i, s := range shares {
		weights[i] = uint64(s.Bps)
	}
	var out []Credit
	for i, amount := range Apportion(fee, weights) {
		if amount.IsPositive() {
			out = append(out, Credit{Destination: shares[i].Destination, Amount: amount})
		}
	}
	return out
}
