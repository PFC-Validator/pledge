package types

import (
	"slices"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/pledgeway"
)

// DefaultGenesis is an empty module.
func DefaultGenesis() *GenesisState { return &GenesisState{Params: DefaultParams()} }

type numbered struct {
	object string
	number uint64
}

// Validate checks every record and that the records agree with each other.
func (g GenesisState) Validate() error {
	if err := g.Params.Validate(); err != nil {
		return err
	}
	markets := make(map[string]Market, len(g.Markets))
	for _, m := range g.Markets {
		if err := m.Validate(Ceilings()); err != nil {
			return err
		}
		if _, ok := markets[m.Id]; ok {
			return invalid("market %s appears twice", m.Id)
		}
		if m.CreatedHeight < 0 || m.LastBatchHeight < 0 || (m.LastBatch == 0) != (m.LastPrice == 0) || m.LastPrice > MaxPrice {
			return invalid("market %s is not in a possible state", m.Id)
		}
		if m.SequenceHeight < 0 || m.PriorSequence > m.LastSequence || m.LastSequence > 0 && m.PriorSequence == m.LastSequence ||
			m.RunSequence > m.LastSequence || m.RunSequence > 0 && m.LastBatch == 0 {
			return invalid("the sequences of market %s do not fit together", m.Id)
		}
		markets[m.Id] = m
	}
	orders := make(map[string]*Order, len(g.Orders))
	uses := make(map[string]string, len(g.Uses))
	for _, u := range g.Uses {
		if _, _, err := pledgeway.ParseRef(u.Reservation, Ceilings().MaxIdLength); err != nil {
			return err
		}
		if err := ValidateOrderID(u.IntentId); err != nil {
			return err
		}
		if uses[u.Reservation] != "" {
			return invalid("reservation %s backs two intents", u.Reservation)
		}
		uses[u.Reservation] = u.IntentId
	}
	sequences := make(map[numbered]bool, len(g.Orders))
	for i := range g.Orders {
		o := g.Orders[i]
		m, ok := markets[o.Terms.Market]
		if !ok || orders[o.Id] != nil {
			return invalid("order %.80q appears twice or has no market", o.Id)
		}
		if err := o.validate(m); err != nil {
			return err
		}
		if sequences[numbered{m.Id, o.Sequence}] {
			return invalid("two orders of market %s have sequence %d", m.Id, o.Sequence)
		}
		if (o.IsOpen() && !o.Collected) != (uses[o.Terms.Reservation] == o.Id) {
			return invalid("the reservation of order %s does not match its state", o.Id)
		}
		sequences[numbered{m.Id, o.Sequence}] = true
		orders[o.Id] = &o
	}
	if err := g.validateBatches(markets, orders); err != nil {
		return err
	}
	return g.validateRest()
}

func (o Order) validate(m Market) error {
	if err := ValidateOrderID(o.Id); err != nil {
		return err
	}
	if _, err := pledgeway.Address("principal", o.Principal); err != nil {
		return err
	}
	if err := o.Terms.Validate(Ceilings()); err != nil {
		return err
	}
	most, err := o.Terms.MaxDebit(m)
	if err != nil {
		return err
	}
	for _, i := range []sdkmath.Int{o.Spent, o.Received, o.Fee, o.Held, o.Owed} {
		if !inRange(i, MaxAmount) {
			return invalid("order %s has an amount out of range", o.Id)
		}
	}
	if o.State < OrderState_ORDER_STATE_OPEN || o.State > OrderState_ORDER_STATE_EXPIRED ||
		o.Sequence == 0 || o.Sequence > m.LastSequence || o.Filled > o.Terms.Lots || o.Revision == 0 ||
		(o.State == OrderState_ORDER_STATE_FILLED) != (o.Left() == 0) || o.IsOpen() != (o.ClosedHeight == 0) ||
		(o.State == OrderState_ORDER_STATE_SUSPENDED) != (o.Reason != "") || len(o.Reason) > 64 || o.OpenedHeight < 0 ||
		o.OpenedHeight > m.SequenceHeight || (o.OpenedHeight == m.SequenceHeight) != (o.Sequence > m.PriorSequence) ||
		!o.Fee.Equal(Share(o.Spent, o.Terms.Fee.Bps)) {
		return invalid("order %s is not in a possible state", o.Id)
	}
	if rest := most.Amount.Sub(o.Debited()); !o.Collected && !o.Held.IsZero() || !o.Collected && !o.Owed.IsZero() || o.Owed.GT(o.Received) ||
		o.Collected && !o.Held.Equal(rest) && (o.IsOpen() || !o.Held.IsZero()) {
		return invalid("order %s holds %s and owes %s, which does not fit its fills", o.Id, o.Held, o.Owed)
	}
	return nil
}

// validateBatches adds the fills up again: to their batch, where both sides
// have to match, and to their order.
func (g GenesisState) validateBatches(markets map[string]Market, orders map[string]*Order) error {
	type sums struct {
		batch             Batch
		bought, sold      uint64
		fills             uint32
		baseFee, quoteFee sdkmath.Int
	}
	zero := sdkmath.ZeroInt()
	batches := make(map[numbered]*sums, len(g.Batches))
	counts := make(map[string]uint64, len(markets))
	for _, b := range g.Batches {
		m, ok := markets[b.Market]
		key := numbered{b.Market, b.Number}
		if !ok || b.Number == 0 || b.Number > m.LastBatch || batches[key] != nil || len(b.Digest) != 32 || b.Height < 0 ||
			b.Lots == 0 || b.Price == 0 || b.Price > MaxPrice || !inRange(b.BaseFee, MaxAmount) || !inRange(b.QuoteFee, MaxAmount) {
			return invalid("batch %d of market %.260q is not in a possible state", b.Number, b.Market)
		}
		if _, err := pledgeway.Address("executor", b.Executor); err != nil {
			return err
		}
		batches[key] = &sums{batch: b, baseFee: zero, quoteFee: zero}
		counts[b.Market]++
	}
	for _, m := range g.Markets {
		if counts[m.Id] != m.LastBatch {
			return invalid("market %s has %d of %d batches", m.Id, counts[m.Id], m.LastBatch)
		}
	}
	type done struct {
		lots                 uint64
		spent, received, fee sdkmath.Int
	}
	byOrder := make(map[string]*done, len(orders))
	seen := make(map[numbered]bool, len(g.Fills))
	for _, f := range g.Fills {
		s, o := batches[numbered{f.Market, f.Batch}], orders[f.OrderId]
		if s == nil || o == nil || o.Terms.Market != f.Market || seen[numbered{f.OrderId, f.Batch}] {
			return invalid("the fill of order %.80q in batch %d has no order or batch, or appears twice", f.OrderId, f.Batch)
		}
		seen[numbered{f.OrderId, f.Batch}] = true
		m := markets[f.Market]
		gives, gets, err := m.Legs(o.Terms.Side, f.Lots, f.Price)
		if err != nil {
			return err
		}
		if f.Lots == 0 || f.Lots > MaxLots || f.Price != s.batch.Price || f.Spent.Amount.IsNil() || f.Received.Amount.IsNil() || !f.Spent.IsEqual(gives) || !f.Received.IsEqual(gets) ||
			!inRange(f.Fee, MaxAmount) || f.FeeRevision != o.Terms.Fee.Revision {
			return invalid("the fill of order %s in batch %d is wrong", f.OrderId, f.Batch)
		}
		s.fills++
		if o.Terms.Side == Side_SIDE_BUY {
			s.bought, s.quoteFee = s.bought+f.Lots, s.quoteFee.Add(f.Fee)
		} else {
			s.sold, s.baseFee = s.sold+f.Lots, s.baseFee.Add(f.Fee)
		}
		d := byOrder[f.OrderId]
		if d == nil {
			d = &done{spent: zero, received: zero, fee: zero}
			byOrder[f.OrderId] = d
		}
		d.lots, d.spent, d.received, d.fee = d.lots+f.Lots, d.spent.Add(gives.Amount), d.received.Add(gets.Amount), d.fee.Add(f.Fee)
	}
	for _, b := range g.Batches {
		s := batches[numbered{b.Market, b.Number}]
		if s.bought != b.Lots || s.sold != b.Lots || s.fills != b.Fills || !s.baseFee.Equal(b.BaseFee) || !s.quoteFee.Equal(b.QuoteFee) {
			return invalid("the fills of batch %d of market %s do not add up to it", b.Number, b.Market)
		}
	}
	for _, o := range g.Orders {
		d := byOrder[o.Id]
		if d == nil {
			d = &done{spent: zero, received: zero, fee: zero}
		}
		if d.lots != o.Filled || !d.spent.Equal(o.Spent) || !d.received.Equal(o.Received) || !d.fee.Equal(o.Fee) {
			return invalid("the fills of order %s do not add up to it", o.Id)
		}
	}
	return nil
}

func (g GenesisState) validateRest() error {
	trades := make(map[string]bool, len(g.Trades))
	for _, t := range g.Trades {
		if trades[t.AcceptId] {
			return invalid("trade %s appears twice", t.AcceptId)
		}
		trades[t.AcceptId] = true
		if err := t.validate(); err != nil {
			return err
		}
	}
	marks := make(map[[2]string]bool, len(g.CancelMarks))
	for _, c := range g.CancelMarks {
		if err := ValidateOrderID(c.OrderId); err != nil {
			return err
		}
		if _, err := pledgeway.Address("principal", c.Principal); err != nil {
			return err
		}
		if marks[[2]string{c.Principal, c.OrderId}] || c.Height < 0 {
			return invalid("the cancel mark of order %s is wrong or appears twice", c.OrderId)
		}
		marks[[2]string{c.Principal, c.OrderId}] = true
	}
	return nil
}

func (t Trade) validate() error {
	for _, id := range []string{t.AcceptId, t.QuoteId} {
		if err := ValidateOrderID(id); err != nil {
			return err
		}
	}
	accounts := []string{t.Taker, t.Maker, t.Beneficiary, t.Executor}
	for _, f := range t.OutputFees {
		accounts = append(accounts, f.Recipient)
	}
	for _, a := range accounts {
		if _, err := pledgeway.Address("account", a); err != nil {
			return err
		}
	}
	for _, c := range []sdk.Coin{t.Input, t.Gross} {
		if err := validateCoin("a trade", c); err != nil {
			return err
		}
	}
	paid := t.Net
	if !inRange(t.Fee, MaxAmount) || !inRange(paid, MaxAmount) || t.Height < 0 ||
		slices.ContainsFunc(t.OutputFees, func(f PaidFee) bool { return !inRange(f.Amount, MaxAmount) }) {
		return invalid("trade %s has an amount out of range", t.AcceptId)
	}
	for _, f := range t.OutputFees {
		paid = paid.Add(f.Amount)
	}
	if !paid.Equal(t.Gross.Amount) {
		return invalid("trade %s paid %s of %s", t.AcceptId, paid, t.Gross)
	}
	return nil
}
