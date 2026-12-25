package keeper

import (
	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/marketdata/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// SetAsset stores the next version of a description. It gives nobody any
// right.
func (k *Keeper) SetAsset(ctx sdk.Context, a types.Asset) (types.AssetBinding, error) {
	a.Id = types.AssetID(a.ChainId, a.Kind, a.Reference)
	last, version, found, err := latest(ctx, k.Assets, a.Id)
	if err != nil {
		return types.AssetBinding{}, err
	}
	a.Version, a.Height = version+1, ctx.BlockHeight()
	if err := a.Validate(); err != nil {
		return types.AssetBinding{}, err
	}
	if found {
		if err := a.Follows(last); err != nil {
			return types.AssetBinding{}, err
		}
	}
	if err := k.Assets.Set(ctx, collections.Join(a.Id, a.Version), a); err != nil {
		return types.AssetBinding{}, err
	}
	emit(ctx, "AssetRegistered", a.Id, a.Version, sdk.NewAttribute("chain", a.ChainId), sdk.NewAttribute("reference", a.Reference))
	return a.Bind()
}

// VerifyAsset implements expected.MarketData.
func (k *Keeper) VerifyAsset(ctx sdk.Context, b types.AssetBinding, kind types.AssetKind, reference string) (types.Asset, error) {
	if b.Id != types.AssetID(ctx.ChainID(), kind, reference) {
		return types.Asset{}, pledgeway.Terminal(errorsmod.Wrapf(pledgeway.ErrEvidence, "the signed asset is not %.128q of this chain", reference))
	}
	if b.Version == 0 {
		return types.Asset{}, pledgeway.Terminal(errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "an asset binding needs a version"))
	}
	a, err := get(ctx, k.Assets, "asset", types.Ref{Id: b.Id, Version: b.Version})
	if err != nil {
		return types.Asset{}, err
	}
	return a, b.Check(a)
}

// SetSource stores the next version of a source.
func (k *Keeper) SetSource(ctx sdk.Context, s types.Source) (uint64, error) {
	_, version, _, err := latest(ctx, k.Sources, s.Id)
	if err != nil {
		return 0, err
	}
	s.Version, s.Height, s.Retired = version+1, ctx.BlockHeight(), false
	if err := s.Validate(); err != nil {
		return 0, err
	}
	params, err := k.Params.Get(ctx)
	if err != nil {
		return 0, err
	}
	if err := k.checkSource(ctx, s, params.MaxDepth); err != nil {
		return 0, err
	}
	for _, need := range s.Needs() {
		n, err := get(ctx, k.Sources, "source", need)
		if err != nil {
			return 0, err
		}
		if n.Retired {
			return 0, errorsmod.Wrapf(pledgeway.ErrState, "source %s version %d is retired", n.Id, n.Version)
		}
	}
	if err := k.Sources.Set(ctx, collections.Join(s.Id, s.Version), s); err != nil {
		return 0, err
	}
	emit(ctx, "SourceRegistered", s.Id, s.Version, sdk.NewAttribute("base", s.Base.Id), sdk.NewAttribute("quote", s.Quote.Id))
	return s.Version, nil
}

// checkSource checks everything a source refers to.
func (k *Keeper) checkSource(ctx sdk.Context, s types.Source, maxDepth uint32) error {
	for _, ref := range []types.Ref{s.Base, s.Quote} {
		if _, err := get(ctx, k.Assets, "asset", ref); err != nil {
			return err
		}
	}
	if s.Calendar != nil {
		if _, err := get(ctx, k.Calendars, "calendar", *s.Calendar); err != nil {
			return err
		}
	}
	if r := s.GetRedemption(); r != nil && k.rates[r.Provider] == nil {
		return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "no redemption rate %.80q in this version", r.Provider)
	}
	if x := s.GetExecutable(); x != nil && k.venues[x.Provider] == nil {
		return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "no venue %.80q in this version", x.Provider)
	}
	// Only a redemption rests on something that can rest on more, so this
	// follows one line.
	next := s
	for depth := uint32(1); ; depth++ {
		var underlying, compare *types.Source
		for _, need := range next.Needs() {
			if need.Id == s.Id {
				return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "source %s would depend on itself", s.Id)
			}
		}
		if next.Compare != nil {
			c, err := get(ctx, k.Sources, "source", *next.Compare)
			if err != nil {
				return err
			}
			compare = &c
		}
		r := next.GetRedemption()
		if r != nil {
			if depth > maxDepth {
				return errorsmod.Wrapf(pledgeway.ErrLimit, "source %s rests on more than %d redemptions", s.Id, maxDepth)
			}
			u, err := get(ctx, k.Sources, "source", r.Underlying)
			if err != nil {
				return err
			}
			underlying = &u
		}
		if err := next.Fits(underlying, compare); err != nil {
			return err
		}
		if r == nil {
			return nil
		}
		next = *underlying
	}
}

// RetireSource ends one version. What rests on it has no value from then on.
func (k *Keeper) RetireSource(ctx sdk.Context, ref types.Ref) error {
	if err := ref.Validate(); err != nil {
		return err
	}
	s, err := get(ctx, k.Sources, "source", ref)
	if err != nil {
		return err
	}
	if s.Retired {
		return errorsmod.Wrapf(pledgeway.ErrState, "source %s version %d is retired", ref.Id, ref.Version)
	}
	err = k.Pins.Walk(ctx, nil, func(_ collections.Pair[string, string], p types.Pin) (bool, error) {
		if p.Source == ref {
			return true, errorsmod.Wrapf(pledgeway.ErrState, "source %s version %d prices %s in %s", ref.Id, ref.Version, p.BaseDenom, p.QuoteDenom)
		}
		return false, nil
	})
	if err != nil {
		return err
	}
	s.Retired = true
	emit(ctx, "SourceRetired", ref.Id, ref.Version)
	return k.Sources.Set(ctx, collections.Join(ref.Id, ref.Version), s)
}

// SetCalendar stores the next version of a calendar.
func (k *Keeper) SetCalendar(ctx sdk.Context, c types.Calendar) (uint64, error) {
	_, version, _, err := latest(ctx, k.Calendars, c.Id)
	if err != nil {
		return 0, err
	}
	c.Version, c.Height = version+1, ctx.BlockHeight()
	if err := c.Validate(); err != nil {
		return 0, err
	}
	emit(ctx, "CalendarRegistered", c.Id, c.Version, sdk.NewAttribute("authority", c.Authority))
	return c.Version, k.Calendars.Set(ctx, collections.Join(c.Id, c.Version), c)
}

// SetHalt stops every source with the calendar, or lets them go on.
func (k *Keeper) SetHalt(ctx sdk.Context, signer, calendar string, halted bool, reason string) (uint64, error) {
	c, err := get(ctx, k.Calendars, "calendar", types.Ref{Id: calendar})
	if err != nil {
		return 0, err
	}
	if signer != c.Authority {
		if err := k.authorize(signer); err != nil {
			return 0, err
		}
	}
	last, _, err := lookup(ctx, k.Halts, calendar)
	if err != nil || last.Halted == halted {
		return last.Revision, err
	}
	h := types.Halt{Calendar: calendar, Revision: last.Revision + 1, Halted: halted, Reason: reason, Signer: signer, Height: ctx.BlockHeight()}
	if err := h.Validate(); err != nil {
		return 0, err
	}
	name := "MarketResumed"
	if halted {
		name = "MarketHalted"
	}
	emit(ctx, name, calendar, h.Revision, sdk.NewAttribute("signer", signer), sdk.NewAttribute("reason", reason))
	return h.Revision, k.Halts.Set(ctx, calendar, h)
}

// SetPin chooses the source that prices a pair of this chain's denoms.
func (k *Keeper) SetPin(ctx sdk.Context, p types.Pin) error {
	key, pair := collections.Join(p.BaseDenom, p.QuoteDenom), p.BaseDenom+" "+p.QuoteDenom
	if p.Source == (types.Ref{}) {
		if has, err := k.Pins.Has(ctx, key); err != nil {
			return err
		} else if !has {
			return errorsmod.Wrapf(pledgeway.ErrNotFound, "no pin for %.260q", pair)
		}
		emit(ctx, "PriceUnpinned", pair, 0)
		return k.Pins.Remove(ctx, key)
	}
	if err := k.checkPin(ctx, p); err != nil {
		return err
	}
	emit(ctx, "PricePinned", pair, p.Source.Version, sdk.NewAttribute("source", p.Source.Id))
	return k.Pins.Set(ctx, key, p)
}

func (k *Keeper) checkPin(ctx sdk.Context, p types.Pin) error {
	if err := p.Validate(); err != nil {
		return err
	}
	s, err := get(ctx, k.Sources, "source", p.Source)
	if err != nil {
		return err
	}
	if s.Retired || s.Shadow || s.GetExecutable() != nil {
		return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "source %s version %d is retired, a shadow or a quote", s.Id, s.Version)
	}
	base, quote, err := k.pair(ctx, s)
	if err != nil {
		return err
	}
	here := func(denom string) string { return types.AssetID(ctx.ChainID(), types.AssetKind_ASSET_KIND_BANK, denom) }
	if base.Id != here(p.BaseDenom) || quote.Id != here(p.QuoteDenom) {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "source %s version %d does not price %s in %s of this chain", s.Id, s.Version, p.BaseDenom, p.QuoteDenom)
	}
	if _, scale, _ := types.PerBaseUnit(types.MaxAmount, s.Decimals, base.Decimals, quote.Decimals); scale > types.MaxScale {
		return errorsmod.Wrapf(pledgeway.ErrLimit, "a price between these assets needs %d decimals", scale)
	}
	return nil
}

func (k *Keeper) pair(ctx sdk.Context, s types.Source) (base, quote types.Asset, err error) {
	if base, err = get(ctx, k.Assets, "asset", s.Base); err != nil {
		return base, quote, err
	}
	quote, err = get(ctx, k.Assets, "asset", s.Quote)
	return base, quote, err
}
