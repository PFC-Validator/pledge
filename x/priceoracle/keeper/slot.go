package keeper

import (
	"cmp"
	"errors"
	"slices"

	"cosmossdk.io/collections"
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
			if err == nil && s.k.wentBack(r) {
				err = errors.New("this validator already reported a younger observation")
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
// in this block. The next proposer can show the votes. When proposers with more
// than a third of the power leave as much open, the price counts all the same,
// because this could go on for ever.
//
// Prices are in the order of the heights that they were signed at, which nobody
// can fake. An observation time decides only whether its own report counts, so
// a minority with false times cannot keep out what the others agree on. That
// readers do not go back is up to each validator, in Extend.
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
		wide := func() bool { return !bounded || !f.Near(last, low) || !f.Near(last, high) }
		hold := false
		if !votes.Quorum(power) {
			ctx.EventManager().EmitEvent(newEvent("PriceQuorumMissed", f.Id,
				number("signed_height", votes.Height), number("power", power), number("unseen_power", votes.Unseen), number("total_power", votes.TotalPower)))
			hold = known && votes.Possible(power) && wide()
			if _, err := s.k.usual(ctx, f.Id, votes, hold); err != nil {
				return err
			}
		} else {
			from := weightedMedian(reports[i], power, value, compareInt)
			next := types.Price{
				Feed: f.Id, Version: f.Version, Decimals: f.Decimals, Base: f.Base, Quote: f.Quote,
				ObservedAt: oldestMedian(reports[i], power, votes.Unseen), SignedHeight: votes.Height, AppliedHeight: ctx.BlockHeight(),
				Power: power, TotalPower: votes.TotalPower, Simulated: f.Simulated, Shadow: f.Shadow,
			}
			if known {
				from = last.Value
				next.ObservedAt = max(next.ObservedAt, last.ObservedAt)
			}
			// The value in the range that is closest to the last price.
			next.Value = sdkmath.MaxInt(low, sdkmath.MinInt(high, from))
			last = next
			hold = wide()
			usual, err := s.k.usual(ctx, f.Id, votes, hold)
			if err != nil {
				return err
			}
			hold = hold && !usual
			if err := s.k.record(ctx, last); err != nil {
				return err
			}
			ctx.EventManager().EmitEvent(newEvent("PriceUpdated", f.Id,
				sdk.NewAttribute("value", last.Value.String()), number("decimals", int64(last.Decimals)), number("feed_version", int64(last.Version)),
				number("signed_height", last.SignedHeight), number("observed_at", last.ObservedAt),
				number("power", last.Power), number("total_power", last.TotalPower)))
		}
		if !hold {
			continue
		}
		// A last price that was held already stays marked by its own height.
		held, err := s.k.held(ctx, f.Id)
		if err != nil {
			return err
		}
		if held != last.AppliedHeight {
			held = ctx.BlockHeight()
		}
		if err := s.k.Held.Set(ctx, f.Id, held); err != nil {
			return err
		}
		ctx.EventManager().EmitEvent(newEvent("PriceHeld", f.Id,
			number("signed_height", votes.Height), number("power", power), number("unseen_power", votes.Unseen), number("total_power", votes.TotalPower)))
	}
	return nil
}

// usual records whether this block's proposer left out votes that could have
// moved the price far, and reports whether the last blocks of proposers with more
// than a third of the power did. One of them is honest, so it is not only votes
// that somebody hides. The power that a block may hide leaves out validators that
// are known to be absent, but a minority can take turns: each is away for a few
// proposers, and the others report what makes the missing vote decide. Without
// this it could hold the price for ever. Only each proposer's last block counts,
// so showing all votes once does not start the wait again.
func (k *Keeper) usual(ctx sdk.Context, feed string, votes voteext.Votes, wide bool) (bool, error) {
	power := map[string]int64{}
	for _, v := range votes.Validators {
		power[string(v.Address)] = v.Power
	}
	if _, ok := power[string(votes.Proposer)]; ok {
		change := k.Wide.Remove
		if wide {
			change = k.Wide.Set
		}
		if err := change(ctx, collections.Join(feed, votes.Proposer)); err != nil {
			return false, err
		}
	}
	if !wide {
		return false, nil
	}
	it, err := k.Wide.Iterate(ctx, collections.NewPrefixedPairRange[string, []byte](feed))
	if err != nil {
		return false, err
	}
	keys, err := it.Keys()
	if err != nil {
		return false, err
	}
	sum := int64(0)
	for _, key := range keys {
		p, ok := power[string(key.K2())]
		if !ok {
			// This validator left the set.
			if err := k.Wide.Remove(ctx, key); err != nil {
				return false, err
			}
		}
		sum += p
	}
	return sum*3 > votes.TotalPower, nil
}

// medianRange returns the lowest and the highest median that the reports can
// have after validators with at most the unseen power add theirs. The extremes
// come when all of them are below or above every other report. With half of the
// power they could set any price.
func medianRange(reports []report, power, unseen int64) (low, high sdkmath.Int, bounded bool) {
	if unseen >= power {
		return low, high, false
	}
	return weightedMedian(reports, power-unseen, value, compareInt), weightedMedian(reports, power+unseen, value, compareInt), true
}

func value(r report) sdkmath.Int { return r.Value }

// oldestMedian returns the oldest median of the observation times that the
// reports can have after the unseen validators add theirs, so that hiding votes
// does not make a price look younger.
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
