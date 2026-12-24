package keeper

import (
	"cmp"
	"slices"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/priceoracle/types"
	voteext "github.com/terra-money/core/v2/x/voteext/types"
)

// Slot returns the module's part of the vote extension.
func (k *Keeper) Slot() voteext.Slot { return slot{k} }

type slot struct{ k *Keeper }

func (slot) Info() voteext.SlotInfo {
	return voteext.SlotInfo{Slot: voteext.SlotPrices, Name: types.ModuleName, Version: types.SlotVersion, MaxBytes: types.MaxSlotBytes}
}

// Extend reports every feed for which this validator has a usable quote.
func (s slot) Extend(ctx sdk.Context) ([]byte, error) {
	if s.k.observations == nil {
		return nil, nil
	}
	feeds, err := s.k.feeds(ctx)
	if err != nil {
		return nil, err
	}
	latest := s.k.observations.Latest()
	var out types.PriceSlot
	for _, f := range feeds {
		if !f.ActiveAt(ctx.BlockHeight()) {
			continue
		}
		for _, q := range latest.Quotes {
			// Fixture data must never reach a feed that is taken for real.
			if q.Source != f.Source || q.Base != f.Base || q.Quote != f.Quote || q.Simulated && !f.Simulated {
				continue
			}
			value, err := types.Normalize(q.Price, f.Decimals)
			r := types.Report{Feed: f.Id, Version: f.Version, Value: value, ObservedAt: q.ObservedAt}
			if err == nil {
				err = f.Check(r, ctx.BlockTime().Unix())
			}
			if err != nil {
				ctx.Logger().Info("abstaining from a price", "feed", f.Id, "err", err)
				continue
			}
			out.Reports = append(out.Reports, r)
		}
	}
	if len(out.Reports) == 0 {
		return nil, nil
	}
	return out.Marshal()
}

// report is a valid report with its validator's power.
type report struct {
	types.Report
	power int64
}

// Apply updates each feed that more than two thirds of the voting power
// reported on. A feed without that keeps its price and its age.
//
// A proposer can leave votes out, so the block shows a range that the median of
// all votes is in. The new price is the value in it that is closest to the last
// one. So it is never past the median of all votes, and hiding votes can delay
// a move but not make one. When the range is too wide, the price does not count
// in this block. The next proposer can show the votes.
func (s slot) Apply(ctx sdk.Context, votes voteext.Votes) error {
	feeds, err := s.k.feeds(ctx)
	if err != nil {
		return err
	}
	reports := make([][]report, len(feeds))
	for _, v := range votes.Votes {
		sent, err := types.DecodeSlot(v.Data)
		if err != nil {
			ctx.Logger().Info("ignoring a price slot", "validator", sdk.ConsAddress(v.Validator).String(), "err", err)
			continue
		}
		for _, r := range sent {
			i := slices.IndexFunc(feeds, func(f types.Feed) bool { return f.Id == r.Feed })
			if i < 0 || !feeds[i].ActiveAt(votes.Height) || feeds[i].Check(r, ctx.BlockTime().Unix()) != nil {
				continue
			}
			reports[i] = append(reports[i], report{r, v.Power})
		}
	}
	for i, f := range feeds {
		if !f.ActiveAt(votes.Height) {
			continue
		}
		power := int64(0)
		for _, r := range reports[i] {
			power += r.power
		}
		last, known, err := s.k.lastPrice(ctx, f.Id, ctx.BlockHeight())
		if err != nil {
			return err
		}
		known = known && last.Version == f.Version
		low, high, bounded := medianRange(reports[i], power, votes.Unseen)
		if !votes.Quorum(power) {
			ctx.EventManager().EmitEvent(newEvent("PriceQuorumMissed", f.Id,
				number("signed_height", votes.Height), number("power", power), number("unseen_power", votes.Unseen), number("total_power", votes.TotalPower)))
		} else if observed := oldestMedian(reports[i], power, votes.Unseen); known && observed < last.ObservedAt {
			// Restarted readers may still hold what they read before. The price
			// in force is newer, and it ages until they catch up.
			ctx.EventManager().EmitEvent(newEvent("PriceWentBack", f.Id,
				number("signed_height", votes.Height), number("observed_at", observed), number("last_observed_at", last.ObservedAt)))
		} else {
			value := weightedMedian(reports[i], power, func(r report) sdkmath.Int { return r.Value }, compareInt)
			if known {
				value = sdkmath.MaxInt(low, sdkmath.MinInt(high, last.Value))
			}
			last, known = types.Price{
				Feed: f.Id, Version: f.Version, Decimals: f.Decimals, Base: f.Base, Quote: f.Quote,
				Value: value, ObservedAt: observed, SignedHeight: votes.Height, AppliedHeight: ctx.BlockHeight(),
				Power: power, TotalPower: votes.TotalPower, Simulated: f.Simulated, Shadow: f.Shadow,
			}, true
			if err := s.k.record(ctx, last); err != nil {
				return err
			}
			ctx.EventManager().EmitEvent(newEvent("PriceUpdated", f.Id,
				sdk.NewAttribute("value", last.Value.String()), number("decimals", int64(last.Decimals)), number("feed_version", int64(last.Version)),
				number("signed_height", last.SignedHeight), number("observed_at", last.ObservedAt),
				number("power", last.Power), number("total_power", last.TotalPower)))
		}
		nothingHidden := votes.TotalPower > 0 && votes.Unseen == 0
		if nothingHidden || !known || !votes.Possible(power) || bounded && f.Near(last, low) && f.Near(last, high) {
			continue
		}
		if err := s.k.Held.Set(ctx, f.Id, ctx.BlockHeight()); err != nil {
			return err
		}
		ctx.EventManager().EmitEvent(newEvent("PriceHeld", f.Id,
			number("signed_height", votes.Height), number("power", power), number("unseen_power", votes.Unseen), number("total_power", votes.TotalPower)))
	}
	return nil
}

// medianRange returns the lowest and the highest median that the reports can
// have after validators with at most the unseen power add theirs. The extremes
// come when all of them are below or above every other report. With half of the
// power they could set any price.
func medianRange(reports []report, power, unseen int64) (low, high sdkmath.Int, bounded bool) {
	if unseen >= power {
		return low, high, false
	}
	value := func(r report) sdkmath.Int { return r.Value }
	return weightedMedian(reports, power-unseen, value, compareInt), weightedMedian(reports, power+unseen, value, compareInt), true
}

// oldestMedian returns the oldest median of the observation times that the
// reports can have after the unseen validators add theirs. A price that looked
// younger than the median of all votes would keep the next blocks' prices out.
func oldestMedian(reports []report, power, unseen int64) int64 {
	return weightedMedian(reports, power-unseen, func(r report) int64 { return r.ObservedAt }, cmp.Compare[int64])
}

func compareInt(a, b sdkmath.Int) int { return a.BigIntMut().Cmp(b.BigIntMut()) }

// weightedMedian returns the first value, in ascending order, at which the
// power so far reaches half of the total.
func weightedMedian[T any](reports []report, total int64, value func(report) T, compare func(a, b T) int) T {
	sorted := slices.Clone(reports)
	slices.SortStableFunc(sorted, func(a, b report) int { return compare(value(a), value(b)) })
	sum := int64(0)
	for _, r := range sorted {
		if sum += r.power; sum*2 >= total {
			return value(r)
		}
	}
	panic("the total is more than the sum of the reports")
}
