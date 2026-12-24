package types

import (
	"slices"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
)

// Now returns the current height or consensus time.
func (u WindowUnit) Now(ctx sdk.Context) uint64 {
	if u == WindowUnit_WINDOW_UNIT_SECONDS {
		return uint64(max(ctx.BlockTime().Unix(), 0))
	}
	return uint64(max(ctx.BlockHeight(), 0))
}

// NewUsage is a budget that nothing has used.
func NewUsage(scope string, b Budget) BudgetUsage {
	return BudgetUsage{
		Scope: scope, Budget: b.Id, Algorithm: b.Algorithm, Unit: b.Unit, Window: b.Window, BucketWidth: b.BucketWidth,
		Reserved: sdkmath.ZeroInt(),
	}
}

// First is the oldest bucket that still counts. A rolling window at now covers
// the last Window heights or seconds, now included, and every bucket that
// overlaps them.
func (u BudgetUsage) First(now uint64) uint64 {
	if u.Algorithm == WindowAlgorithm_WINDOW_ALGORITHM_FIXED {
		return now / u.BucketWidth
	}
	if now+1 < u.Window {
		return 0
	}
	return (now + 1 - u.Window) / u.BucketWidth
}

// Prune drops the buckets that no longer count.
func (u *BudgetUsage) Prune(now uint64) {
	first := u.First(now)
	u.Buckets = slices.DeleteFunc(slices.Clone(u.Buckets), func(b Bucket) bool { return b.Index < first })
}

// Used is the sum of the buckets. Prune first.
func (u BudgetUsage) Used() sdkmath.Int {
	total := sdkmath.ZeroInt()
	for _, b := range u.Buckets {
		total = total.Add(b.Used)
	}
	return total
}

// Taken is what is not available: used or reserved.
func (u BudgetUsage) Taken() sdkmath.Int { return u.Used().Add(u.Reserved) }

// Remaining is what a capacity leaves. More than it can be taken, after it was
// lowered or when a module recorded what could not wait.
func (u BudgetUsage) Remaining(capacity sdkmath.Int) sdkmath.Int {
	return sdkmath.MaxInt(capacity.Sub(u.Taken()), sdkmath.ZeroInt())
}

// Add uses an amount now.
func (u *BudgetUsage) Add(now uint64, amount sdkmath.Int) { u.put(now/u.BucketWidth, amount) }

func (u *BudgetUsage) put(index uint64, amount sdkmath.Int) {
	if amount.IsZero() {
		return
	}
	i, found := slices.BinarySearchFunc(u.Buckets, index, func(b Bucket, index uint64) int {
		switch {
		case b.Index < index:
			return -1
		case b.Index > index:
			return 1
		}
		return 0
	})
	u.Buckets = slices.Clone(u.Buckets)
	if found {
		u.Buckets[i].Used = u.Buckets[i].Used.Add(amount)
		return
	}
	u.Buckets = slices.Insert(u.Buckets, i, Bucket{Index: index, Used: amount})
}

// NextRefill is when the oldest bucket stops counting, or zero.
func (u BudgetUsage) NextRefill() uint64 {
	if len(u.Buckets) == 0 {
		return 0
	}
	end := (u.Buckets[0].Index + 1) * u.BucketWidth
	if u.Algorithm == WindowAlgorithm_WINDOW_ALGORITHM_FIXED {
		return end
	}
	return end + u.Window - 1
}

// Rebase carries what still counts over to a new version of the budget, so
// that an update cannot free capacity. Use goes into the new bucket that holds
// the end of its old one, and into the current bucket when the unit changed.
func (u BudgetUsage) Rebase(ctx sdk.Context, b Budget) BudgetUsage {
	u.Prune(u.Unit.Now(ctx))
	next := NewUsage(u.Scope, b)
	next.Reserved = u.Reserved
	current := b.Unit.Now(ctx) / b.BucketWidth
	for _, old := range u.Buckets {
		index := current
		if u.Unit == b.Unit {
			index = min(((old.Index+1)*u.BucketWidth-1)/b.BucketWidth, current)
		}
		next.put(index, old.Used)
	}
	next.Prune(b.Unit.Now(ctx))
	return next
}
