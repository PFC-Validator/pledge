package types

import (
	"strconv"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/exact"
)

// DefaultParams returns the starting limits.
func DefaultParams() Params {
	return Params{MaxIdLength: 64, MaxPageSize: 100, MaxSlots: 31, MaxOpenBids: 50, MaxBlockActivations: 100}
}

// Ceilings are the highest limits governance can set. Genesis is checked
// against them and not against the current parameters, because a record
// accepted before a limit was lowered must still import.
func Ceilings() Params {
	return Params{MaxIdLength: 128, MaxPageSize: 1_000, MaxSlots: 100, MaxOpenBids: 1_000, MaxBlockActivations: 1_000}
}

// Validate checks every limit for a usable range.
func (p Params) Validate() error {
	c := Ceilings()
	for _, l := range []struct {
		name       string
		value, max uint32
	}{
		{"max_id_length", p.MaxIdLength, c.MaxIdLength},
		{"max_page_size", p.MaxPageSize, c.MaxPageSize},
		{"max_slots", p.MaxSlots, c.MaxSlots},
		{"max_open_bids", p.MaxOpenBids, c.MaxOpenBids},
		{"max_block_activations", p.MaxBlockActivations, c.MaxBlockActivations},
	} {
		if l.value == 0 || l.value > l.max {
			return invalid("%s must be 1 to %d", l.name, l.max)
		}
	}
	return nil
}

// Validate checks a queue's terms.
func (t Terms) Validate(p Params) error {
	if _, _, err := pledgeway.ParseRef(t.Market, p.MaxIdLength); err != nil {
		return err
	}
	if err := pledgeway.ValidateID(t.Handler, p.MaxIdLength); err != nil {
		return err
	}
	for _, d := range []string{t.CollateralDenom, t.SettlementDenom} {
		if err := sdk.ValidateDenom(d); err != nil {
			return invalid("%v", err)
		}
	}
	if t.CollateralDenom == t.SettlementDenom {
		return invalid("the collateral and the settlement asset must differ")
	}
	if len(t.DiscountsBps) == 0 || len(t.DiscountsBps) > int(p.MaxSlots) {
		return invalid("a queue needs 1 to %d slots", p.MaxSlots)
	}
	for i, d := range t.DiscountsBps {
		if d >= BasisPoints || i > 0 && d <= t.DiscountsBps[i-1] {
			return invalid("the discounts must ascend and stay below %d", BasisPoints)
		}
	}
	if t.ActivationDelaySeconds <= 0 || t.ActivationDelaySeconds > MaxDelaySeconds {
		return invalid("activation_delay_seconds must be 1 to %d", MaxDelaySeconds)
	}
	if !exact.Positive(t.MinBid) {
		return invalid("min_bid must be positive and at most 2^128")
	}
	if t.MaxSlotsPerFill == 0 || int(t.MaxSlotsPerFill) > len(t.DiscountsBps) {
		return invalid("max_slots_per_fill must be 1 to the number of slots")
	}
	if t.LiquidatorFeeBps >= BasisPoints || t.ReserveFeeBps >= BasisPoints-t.LiquidatorFeeBps {
		return invalid("the fees must leave a part of the proceeds")
	}
	return nil
}

// DefaultGenesis returns an empty module.
func DefaultGenesis() *GenesisState { return &GenesisState{Params: DefaultParams()} }

func roundKey(queue string, slot uint32, round uint64) string {
	return queue + " " + strconv.FormatUint(uint64(slot), 10) + " " + strconv.FormatUint(round, 10)
}

// Validate checks that the state agrees with itself.
func (g GenesisState) Validate() error {
	if err := g.Params.Validate(); err != nil {
		return err
	}
	type sums struct {
		Queue
		waiting, active, residual, collateral, spent, received, deposited, returned, paid sdkmath.Int
		fills                                                                             uint64
	}
	zero := sdkmath.ZeroInt()
	queues := make(map[string]*sums, len(g.Queues))
	for _, q := range g.Queues {
		if _, _, err := pledgeway.ParseRef(q.Id, Ceilings().MaxIdLength); err != nil {
			return err
		}
		if _, err := pledgeway.Address("owner", q.Owner); err != nil {
			return err
		}
		if err := q.Terms.Validate(Ceilings()); err != nil {
			return err
		}
		if _, ok := queues[q.Id]; ok {
			return invalid("queue %s appears twice", q.Id)
		}
		for _, a := range []sdkmath.Int{q.Waiting, q.Active, q.Residual, q.Collateral, q.SettlementDust, q.CollateralDust, q.Deposited, q.Spent, q.Returned, q.Received, q.Paid} {
			if a.IsNil() || a.IsNegative() {
				return invalid("queue %s has a negative or missing amount", q.Id)
			}
		}
		if !q.Deposited.Equal(q.SettlementOwed().Add(q.Spent).Add(q.Returned)) || !q.Received.Equal(q.CollateralOwed().Add(q.Paid)) {
			return invalid("the totals of queue %s do not add up", q.Id)
		}
		queues[q.Id] = &sums{Queue: q, waiting: zero, active: zero, residual: zero, collateral: zero, spent: zero, received: zero, deposited: zero, returned: zero, paid: zero}
	}
	type part struct {
		Round
		shares, earned sdkmath.Int
	}
	rounds, current := make(map[string]*part, len(g.Rounds)), make(map[string]bool)
	for _, r := range g.Rounds {
		q, ok := queues[r.Queue]
		if !ok || int(r.Slot) >= len(q.Terms.DiscountsBps) || r.Round == 0 || r.Round > q.LastRound {
			return invalid("round %d of queue %s is unknown", r.Round, r.Queue)
		}
		key := roundKey(r.Queue, r.Slot, r.Round)
		if _, ok := rounds[key]; ok {
			return invalid("round %s appears twice", key)
		}
		for _, a := range []sdkmath.Int{r.Funds, r.Shares, r.Collateral, r.Index, r.Remainder, r.Minted} {
			if a.IsNil() || a.IsNegative() {
				return invalid("round %s has a negative or missing amount", key)
			}
		}
		if !r.Shares.IsPositive() || !r.Over && !r.Funds.IsPositive() {
			return invalid("round %s is empty", key)
		}
		if slot := roundKey(r.Queue, r.Slot, 0); !r.Over {
			if current[slot] {
				return invalid("slot %d of queue %s has two rounds at once", r.Slot, r.Queue)
			}
			current[slot] = true
			q.active = q.active.Add(r.Funds)
		} else {
			q.residual = q.residual.Add(r.Funds)
		}
		q.collateral = q.collateral.Add(r.Collateral)
		rounds[key] = &part{Round: r, shares: zero, earned: zero}
	}
	for i, b := range g.Bids {
		q, ok := queues[b.Queue]
		if !ok || b.Id == 0 || b.Id > q.LastBid || int(b.Slot) >= len(q.Terms.DiscountsBps) {
			return invalid("bid %d of queue %s is unknown", b.Id, b.Queue)
		}
		if i > 0 && g.Bids[i-1].Queue == b.Queue && g.Bids[i-1].Id >= b.Id {
			return invalid("the bids of queue %s are not in order", b.Queue)
		}
		if _, err := pledgeway.Address("bidder", b.Bidder); err != nil {
			return err
		}
		for _, a := range []sdkmath.Int{b.Amount, b.Returned, b.Waiting, b.Shares, b.Index, b.Settled, b.Claimable, b.Paid} {
			if a.IsNil() || a.IsNegative() {
				return invalid("bid %d of queue %s has a negative or missing amount", b.Id, b.Queue)
			}
		}
		state := BidState_BID_STATE_CLOSED
		switch {
		case b.Waiting.IsPositive():
			state = BidState_BID_STATE_WAITING
		case b.Open():
			state = BidState_BID_STATE_ACTIVE
		}
		if b.State != state || b.Waiting.IsPositive() && b.Shares.IsPositive() {
			return invalid("bid %d of queue %s is not in the state it says", b.Id, b.Queue)
		}
		// A bid can get back slightly more than it put in: what others lost to
		// rounding when they left stays with those who remain.
		q.deposited, q.returned, q.paid = q.deposited.Add(b.Amount), q.returned.Add(b.Returned), q.paid.Add(b.Paid)
		q.waiting, q.collateral = q.waiting.Add(b.Waiting), q.collateral.Add(b.Claimable)
		if b.Shares.IsPositive() {
			r, ok := rounds[roundKey(b.Queue, b.Slot, b.Round)]
			if !ok || b.Index.GT(r.Start()) {
				return invalid("bid %d of queue %s is in an unknown round", b.Id, b.Queue)
			}
			r.shares = r.shares.Add(b.Shares)
			r.earned = r.earned.Add(r.Unsettled(b))
		}
	}
	for key, r := range rounds {
		if !r.shares.Equal(r.Shares) || r.earned.GT(r.Collateral) {
			return invalid("the bids of round %s do not add up", key)
		}
	}
	for _, f := range g.Fills {
		q, ok := queues[f.Queue]
		if !ok {
			return invalid("fill %s is of an unknown queue", f.Liquidation)
		}
		collateral, cost := zero, zero
		for _, p := range f.Parts {
			collateral, cost = collateral.Add(p.Collateral), cost.Add(p.Cost)
		}
		if !collateral.Equal(f.Collateral) || !cost.Equal(f.Proceeds) {
			return invalid("the parts of fill %s do not add up", f.Liquidation)
		}
		q.spent, q.received, q.fills = q.spent.Add(cost), q.received.Add(collateral), q.fills+1
	}
	for id, q := range queues {
		if !q.waiting.Equal(q.Waiting) || !q.active.Equal(q.Active) || !q.residual.Equal(q.Residual) || !q.collateral.Equal(q.Collateral) {
			return invalid("the bids and rounds of queue %s do not add up", id)
		}
		if !q.deposited.Equal(q.Deposited) || !q.returned.Equal(q.Returned) || !q.paid.Equal(q.Paid) {
			return invalid("the bidders' totals of queue %s do not add up", id)
		}
		if !q.spent.Equal(q.Spent) || !q.received.Equal(q.Received) || q.fills != q.Fills {
			return invalid("the fills of queue %s do not add up", id)
		}
	}
	return nil
}

// SettlementOwed is what the queue's custody must hold of the settlement
// asset, and CollateralOwed of the collateral.
func (q Queue) SettlementOwed() sdkmath.Int {
	return q.Waiting.Add(q.Active).Add(q.Residual).Add(q.SettlementDust)
}

func (q Queue) CollateralOwed() sdkmath.Int { return q.Collateral.Add(q.CollateralDust) }

// Slot returns the slot's discount.
func (t Terms) Slot(slot uint32) (uint32, error) {
	if int(slot) >= len(t.DiscountsBps) {
		return 0, invalid("slot %d does not exist", slot)
	}
	return t.DiscountsBps[slot], nil
}
