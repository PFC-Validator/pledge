package types

import (
	"slices"

	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	lptypes "github.com/terra-money/core/v2/x/alliancelp/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

func invalid(format string, args ...any) error {
	return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, format, args...)
}

func over(format string, args ...any) error {
	return errorsmod.Wrapf(pledgeway.ErrLimit, format, args...)
}

func blocks(name string, n uint64) error {
	if n == 0 || n > MaxBlocks {
		return invalid("%s must be 1 to %d", name, MaxBlocks)
	}
	return nil
}

// Validate checks a configuration by itself. The keeper compares it with the
// venues.
func (c Config) Validate(limits Params) error {
	if _, err := pledgeway.Address("admin", c.Admin); err != nil {
		return err
	}
	if _, err := pledgeway.Address("strategist", c.Strategist); err != nil {
		return err
	}
	if c.Unit == "" || len(c.Unit) > maxName || c.UnitExponent > maxExponent {
		return invalid("the unit needs a name and at most %d decimals", maxExponent)
	}
	if err := c.validateAssets(limits); err != nil {
		return err
	}
	if len(c.Positions) == 0 || len(c.Positions) > int(limits.MaxPositions) {
		return over("name 1 to %d positions", limits.MaxPositions)
	}
	least := uint64(0)
	for i, p := range c.Positions {
		if err := lptypes.ValidateID(p.Venue); err != nil {
			return err
		}
		if i > 0 && c.Positions[i-1].Venue >= p.Venue {
			return invalid("the positions must be in ascending order")
		}
		if p.MinBps > p.MaxBps || p.MaxBps > BasisPoints {
			return invalid("position %s has no valid band", p.Venue)
		}
		least += uint64(p.MinBps)
	}
	if least > BasisPoints {
		return invalid("no plan could give every position its min_bps")
	}
	if c.Scorecard == "" && c.ScoreIdleBps != 0 {
		return invalid("score_idle_bps needs a scorecard")
	}
	if least+uint64(c.ScoreIdleBps) > BasisPoints {
		return invalid("score_idle_bps leaves too little for every position's min_bps")
	}
	if c.Scorecard != "" && len(c.Related) > 0 {
		return invalid("nobody approves the plans that scores make, so there can be no related venues")
	}
	if len(c.Routes) > int(limits.MaxRoutes) {
		return over("name at most %d routes", limits.MaxRoutes)
	}
	if len(c.Related) > int(limits.MaxRoutes+limits.MaxPositions) {
		return over("name fewer related venues")
	}
	for _, names := range [][]string{c.Routes, c.Related} {
		for i, name := range names {
			if err := lptypes.ValidateID(name); err != nil {
				return err
			}
			if slices.Contains(names[:i], name) {
				return invalid("venue %s is named twice", name)
			}
		}
	}
	if c.ToleranceBps > BasisPoints {
		return invalid("tolerance_bps must be at most %d", BasisPoints)
	}
	if err := lptypes.ValidateAmount(c.MinTrade); err != nil {
		return err
	}
	if len(c.MinHarvest) > int(limits.MaxAssets) {
		return over("name at most %d harvest amounts", limits.MaxAssets)
	}
	if err := c.MinHarvest.Validate(); err != nil {
		return invalid("min_harvest: %v", err)
	}
	for _, b := range []struct {
		name string
		n    uint64
	}{{"epoch_blocks", c.EpochBlocks}, {"notice_blocks", c.NoticeBlocks}, {"max_plan_blocks", c.MaxPlanBlocks}} {
		if err := blocks(b.name, b.n); err != nil {
			return err
		}
	}
	if c.Terms.Version != 0 || c.Terms.Height != 0 {
		return invalid("the terms' version and height are assigned")
	}
	return c.Terms.Validate()
}

func (c Config) validateAssets(limits Params) error {
	if len(c.Assets) == 0 || len(c.Assets) > int(limits.MaxAssets) {
		return over("name 1 to %d assets", limits.MaxAssets)
	}
	for i, a := range c.Assets {
		if sdk.ValidateDenom(a.Denom) != nil || i > 0 && c.Assets[i-1].Denom >= a.Denom {
			return invalid("the assets must have valid denoms in ascending order")
		}
		if a.Exponent > maxExponent || a.Base == "" || len(a.Base) > maxName || len(a.Feed) > maxFeed {
			return invalid("asset %s needs a name and at most %d decimals", a.Denom, maxExponent)
		}
		if (a.Feed == "") != (a.Base == c.Unit) {
			return invalid("asset %s needs a feed, unless it is the unit", a.Denom)
		}
	}
	return nil
}

// Asset returns the terms of a denom.
func (c Config) Asset(denom string) (Asset, bool) {
	i := slices.IndexFunc(c.Assets, func(a Asset) bool { return a.Denom == denom })
	if i < 0 {
		return Asset{}, false
	}
	return c.Assets[i], true
}

// Validate checks a plan against the bands.
func (p Plan) Validate(c Config) error {
	if len(p.Targets) != len(c.Positions) {
		return invalid("a plan must name each of the %d positions", len(c.Positions))
	}
	total := uint64(0)
	for i, t := range p.Targets {
		band := c.Positions[i]
		if t.Venue != band.Venue {
			return invalid("target %d must be for %s", i, band.Venue)
		}
		if t.Bps < band.MinBps || t.Bps > band.MaxBps {
			return invalid("the target of %s must be %d to %d", t.Venue, band.MinBps, band.MaxBps)
		}
		total += uint64(t.Bps)
	}
	if total > BasisPoints {
		return invalid("the targets add up to %d, over %d", total, BasisPoints)
	}
	if p.Disclosure == "" && p.related(c) {
		return invalid("a plan that uses a related venue needs a disclosure")
	}
	if len(p.Disclosure) > maxDisclosure {
		return over("a disclosure has at most %d characters", maxDisclosure)
	}
	return nil
}

// related reports whether the plan uses a venue in which the strategist has an
// interest. Every plan can trade on every route.
func (p Plan) related(c Config) bool {
	return slices.ContainsFunc(c.Related, func(venue string) bool {
		return slices.Contains(c.Routes, venue) ||
			slices.ContainsFunc(p.Targets, func(t Target) bool { return t.Venue == venue && t.Bps > 0 })
	})
}

// Usable reports whether nothing stands in the way of a plan any more.
func (p Plan) Usable() bool { return p.Disclosure == "" || p.Approved }

// Stopped reports whether anyone stopped the mandate.
func (m Mandate) Stopped() bool {
	return m.StoppedByOwner || m.StoppedByAdmin || m.StoppedByStrategist
}

// Counts reports whether a harvest is large enough to be collected.
func (c Config) Counts(denom string, amount sdkmath.Int) bool {
	return amount.IsPositive() && amount.GTE(c.MinHarvest.AmountOf(denom))
}

// Venues lists the positions and then the routes that are not positions.
func (c Config) Venues() []string {
	var out []string
	for _, p := range c.Positions {
		out = append(out, p.Venue)
	}
	for _, r := range c.Routes {
		if !slices.Contains(out, r) {
			out = append(out, r)
		}
	}
	return out
}
