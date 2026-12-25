package keeper

import (
	"errors"
	"slices"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/marketdata/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	oracletypes "github.com/terra-money/core/v2/x/priceoracle/types"
)

// Observe implements expected.MarketData.
func (k *Keeper) Observe(ctx sdk.Context, ref types.Ref) (types.Observation, error) {
	s, err := get(ctx, k.Sources, "source", ref)
	if err != nil {
		return types.Observation{}, err
	}
	if s.GetExecutable() != nil {
		return types.Observation{}, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "source %s gives quotes for a size and has no value", s.Id)
	}
	params, err := k.Params.Get(ctx)
	if err != nil {
		return types.Observation{}, err
	}
	return k.observe(ctx, s, params.MaxDepth)
}

// observe values a source. An error is a failure of the store. Everything
// that is wrong with the data is in the status.
func (k *Keeper) observe(ctx sdk.Context, s types.Source, depth uint32) (types.Observation, error) {
	o := types.Observation{
		Source: types.Ref{Id: s.Id, Version: s.Version}, Value: sdkmath.ZeroInt(), Decimals: s.Decimals, Base: s.Base, Quote: s.Quote,
		Shadow: s.Shadow, Lineage: slices.Clone(s.Lineage), Height: ctx.BlockHeight(),
	}
	var faults types.Faults
	if err := k.schedule(ctx, s, &o, &faults); err != nil {
		return o, err
	}
	var err error
	if r := s.GetReference(); r != nil {
		err = k.reference(ctx, *r, &o, &faults)
	} else {
		err = k.redemption(ctx, *s.GetRedemption(), depth, &o, &faults)
	}
	if err != nil {
		return o, err
	}
	if o.Value.IsPositive() {
		if ctx.BlockTime().Unix()-o.ObservedAt > int64(s.MaxAgeSeconds) {
			faults.Add(types.Status_STATUS_STALE, types.ReasonStale)
		}
		if o.Value.LT(s.MinValue) || s.MaxValue.IsPositive() && o.Value.GT(s.MaxValue) {
			faults.Add(types.Status_STATUS_OUT_OF_BAND, types.ReasonOutOfBand)
		}
	}
	if s.Compare != nil {
		if err := k.compare(ctx, s, &o, &faults); err != nil {
			return o, err
		}
	}
	o.Lineage = sorted(o.Lineage)
	o.Status, o.Reasons = faults.Result()
	return o, nil
}

// schedule looks at the opening hours and the halt. Neither changes when the
// last value was observed.
func (k *Keeper) schedule(ctx sdk.Context, s types.Source, o *types.Observation, faults *types.Faults) error {
	if s.Retired {
		faults.Add(types.Status_STATUS_UNAVAILABLE, types.ReasonRetired)
	}
	if s.Calendar == nil {
		return nil
	}
	c, err := get(ctx, k.Calendars, "calendar", *s.Calendar)
	if err != nil {
		return err
	}
	halt, _, err := lookup(ctx, k.Halts, c.Id)
	if err != nil {
		return err
	}
	o.HaltRevision = halt.Revision
	if halt.Halted {
		faults.Add(types.Status_STATUS_HALTED, types.ReasonHalted)
	}
	if !c.OpenAt(ctx.BlockTime().Unix()) {
		faults.Add(types.Status_STATUS_SESSION_CLOSED, types.ReasonSessionClosed)
	}
	return nil
}

func (k *Keeper) reference(ctx sdk.Context, r types.Reference, o *types.Observation, faults *types.Faults) error {
	o.Lineage = append(o.Lineage, "feed:"+r.Feed)
	p, state, err := k.oracle.Price(ctx, r.Feed)
	if errors.Is(err, pledgeway.ErrNotFound) {
		faults.Add(types.Status_STATUS_UNAVAILABLE, types.ReasonInputMissing)
		return nil
	}
	if err != nil {
		return err
	}
	in := types.Input{Kind: "feed", Id: r.Feed, Version: p.Version, Value: sdkmath.ZeroInt(), Decimals: p.Decimals,
		Status: types.Status_STATUS_VALID, ObservedAt: p.ObservedAt, Height: p.AppliedHeight}
	switch state {
	case oracletypes.PriceState_PRICE_STATE_FRESH, oracletypes.PriceState_PRICE_STATE_STALE:
		// Another version can have another meaning, so its number is not shown
		// as this source's value.
		if p.Version != r.FeedVersion || p.Base != r.Base || p.Quote != r.Quote || p.Decimals != o.Decimals ||
			p.Value.IsNil() || !p.Value.IsPositive() || p.Value.GT(types.MaxAmount) {
			in.Status = types.Status_STATUS_UNAVAILABLE
			faults.Add(in.Status, types.ReasonInputVersion)
			break
		}
		in.Value, o.Value, o.ObservedAt = p.Value, p.Value, p.ObservedAt
		o.SignedHeight, o.AppliedHeight, o.Power, o.TotalPower = p.SignedHeight, p.AppliedHeight, p.Power, p.TotalPower
		o.Simulated, o.Shadow = p.Simulated, o.Shadow || p.Shadow
		if state == oracletypes.PriceState_PRICE_STATE_STALE {
			in.Status = types.Status_STATUS_STALE
			faults.Add(in.Status, types.ReasonStale)
		}
	default:
		in.Status = types.Status_STATUS_UNINITIALIZED
		faults.Add(in.Status, types.ReasonUninitialized)
	}
	o.Inputs = append(o.Inputs, in)
	return nil
}

func (k *Keeper) redemption(ctx sdk.Context, r types.Redemption, depth uint32, o *types.Observation, faults *types.Faults) error {
	o.Lineage = append(o.Lineage, "rate:"+r.Provider+"/"+r.Subject)
	if depth == 0 {
		faults.Add(types.Status_STATUS_UNAVAILABLE, types.ReasonTooDeep)
		return nil
	}
	underlying, err := get(ctx, k.Sources, "source", r.Underlying)
	if err != nil {
		return err
	}
	u, err := k.observe(ctx, underlying, depth-1)
	if err != nil {
		return err
	}
	o.Lineage = append(o.Lineage, u.Lineage...)
	o.ObservedAt, o.SignedHeight, o.AppliedHeight = u.ObservedAt, u.SignedHeight, u.AppliedHeight
	o.Power, o.TotalPower = u.Power, u.TotalPower
	o.Simulated, o.Shadow = u.Simulated, o.Shadow || u.Shadow
	if u.Status != types.Status_STATUS_VALID {
		faults.Add(u.Status, types.ReasonInputUnderlying)
		for _, reason := range u.Reasons {
			faults.Add(u.Status, reason)
		}
	}
	rate, status, reason := k.rate(ctx, r)
	if status != types.Status_STATUS_VALID {
		faults.Add(status, reason)
	}
	o.Simulated = o.Simulated || rate.Simulated
	o.Inputs = append(o.Inputs,
		types.Input{Kind: "rate", Id: r.Provider + "/" + r.Subject, Value: rate.Value, Decimals: rate.Decimals, Status: status, Height: rate.Height},
		types.Input{Kind: "underlying", Id: u.Source.Id, Version: u.Source.Version, Value: u.Value, Decimals: u.Decimals, Status: u.Status, ObservedAt: u.ObservedAt, Height: u.AppliedHeight})
	value, ok := types.Redeem(u.Value, rate)
	if !ok || value.IsZero() && u.Value.IsPositive() && rate.Value.IsPositive() {
		faults.Add(types.Status_STATUS_UNAVAILABLE, types.ReasonOverflow)
		return nil
	}
	o.Value = value
	return nil
}

func (k *Keeper) rate(ctx sdk.Context, r types.Redemption) (types.Rate, types.Status, string) {
	none := types.Rate{Value: sdkmath.ZeroInt()}
	provider := k.rates[r.Provider]
	if provider == nil {
		return none, types.Status_STATUS_UNAVAILABLE, types.ReasonInputMissing
	}
	rate, err := provider.Rate(ctx, r.Subject)
	switch {
	case errors.Is(err, pledgeway.ErrNotFound):
		return none, types.Status_STATUS_UNINITIALIZED, types.ReasonUninitialized
	case err != nil:
		return none, types.Status_STATUS_UNAVAILABLE, types.ReasonInputMissing
	case rate.Value.IsNil() || !rate.Value.IsPositive() || rate.Value.GT(types.MaxAmount) || rate.Decimals > types.MaxDecimals || rate.Height > ctx.BlockHeight():
		return none, types.Status_STATUS_UNAVAILABLE, types.ReasonOverflow
	case ctx.BlockHeight()-rate.Height > int64(r.MaxAgeBlocks):
		return rate, types.Status_STATUS_STALE, types.ReasonStale
	}
	return rate, types.Status_STATUS_VALID, ""
}

// compare reads the second source. Without a usable answer from it nobody can
// tell whether the first one is right.
func (k *Keeper) compare(ctx sdk.Context, s types.Source, o *types.Observation, faults *types.Faults) error {
	second, err := get(ctx, k.Sources, "source", *s.Compare)
	if err != nil {
		return err
	}
	c, err := k.observe(ctx, second, 0)
	if err != nil {
		return err
	}
	o.Inputs = append(o.Inputs, types.Input{Kind: "comparison", Id: c.Source.Id, Version: c.Source.Version, Value: c.Value, Decimals: c.Decimals,
		Status: c.Status, ObservedAt: c.ObservedAt, Height: c.AppliedHeight})
	o.Simulated, o.Shadow = o.Simulated || c.Simulated, o.Shadow || c.Shadow
	for _, name := range c.Lineage {
		if slices.Contains(o.Lineage, name) {
			o.SharedLineage = append(o.SharedLineage, name)
		}
	}
	if c.Status != types.Status_STATUS_VALID {
		faults.Add(types.Status_STATUS_UNAVAILABLE, types.ReasonComparisonUnusable)
	} else if o.Value.IsPositive() && types.Diverge(o.Value, o.Decimals, c.Value, c.Decimals, s.MaxDivergenceBps) {
		faults.Add(types.Status_STATUS_DIVERGENT, types.ReasonDivergent)
	}
	return nil
}

func sorted(names []string) []string {
	slices.Sort(names)
	return slices.Compact(names)
}

// RequireValue implements expected.MarketData.
func (k *Keeper) RequireValue(ctx sdk.Context, ref types.Ref, maxAge int64) (types.Observation, error) {
	if ref.Version == 0 {
		return types.Observation{}, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "whoever moves money by a source pins its version")
	}
	params, err := k.Params.Get(ctx)
	if err != nil {
		return types.Observation{}, err
	}
	o, err := k.Observe(ctx, ref)
	if err != nil {
		return types.Observation{}, err
	}
	reasons := o.Reasons
	if maxAge > 0 && ctx.BlockTime().Unix()-o.ObservedAt > maxAge {
		reasons = append(slices.Clone(reasons), types.ReasonTooOldForCaller)
	}
	if err := types.Usable(o.Source, o.Status, reasons, o.Shadow, o.Simulated, params.AllowSimulated); err != nil {
		return types.Observation{}, err
	}
	return o, nil
}

// ReferencePrice implements expected.ReferencePrices with the pinned sources.
func (k *Keeper) ReferencePrice(ctx sdk.Context, base, quote string) (expected.ReferencePrice, error) {
	pin, found, err := lookup(ctx, k.Pins, collections.Join(base, quote))
	if err != nil {
		return expected.ReferencePrice{}, err
	}
	if !found {
		return expected.ReferencePrice{}, errorsmod.Wrapf(pledgeway.ErrNotFound, "no source prices %.128q in %.128q", base, quote)
	}
	o, err := k.RequireValue(ctx, pin.Source, 0)
	if err != nil {
		return expected.ReferencePrice{}, err
	}
	s, err := get(ctx, k.Sources, "source", pin.Source)
	if err != nil {
		return expected.ReferencePrice{}, err
	}
	b, q, err := k.pair(ctx, s)
	if err != nil {
		return expected.ReferencePrice{}, err
	}
	mantissa, scale, ok := types.PerBaseUnit(o.Value, o.Decimals, b.Decimals, q.Decimals)
	if !ok {
		return expected.ReferencePrice{}, types.Usable(o.Source, types.Status_STATUS_UNAVAILABLE, []string{types.ReasonOverflow}, false, false, false)
	}
	return expected.ReferencePrice{Mantissa: mantissa, Scale: scale, ObservedUnixTime: o.ObservedAt}, nil
}
