package types

import (
	"math/big"
	"slices"

	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	intents "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

func invalid(format string, args ...any) error {
	return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, format, args...)
}

// ValidateAmount checks that an amount is positive and within bounds.
func ValidateAmount(field string, amount sdkmath.Int) error {
	if amount.IsNil() || !amount.IsPositive() || amount.GT(MaxAmount) {
		return invalid("%s must be positive and at most 2^128", field)
	}
	return nil
}

func validateCoin(field string, c sdk.Coin) error {
	if err := sdk.ValidateDenom(c.Denom); err != nil {
		return invalid("%s: %v", field, err)
	}
	return ValidateAmount(field, c.Amount)
}

func inRange(i, most sdkmath.Int) bool { return !i.IsNil() && !i.IsNegative() && i.LTE(most) }

// product multiplies whole numbers and refuses more than 2^128.
func product(factors ...*big.Int) (sdkmath.Int, error) {
	p := big.NewInt(1)
	for _, f := range factors {
		p.Mul(p, f)
	}
	if p.Cmp(MaxAmount.BigInt()) > 0 {
		return sdkmath.Int{}, errorsmod.Wrap(pledgeway.ErrLimit, "an amount is above 2^128")
	}
	return sdkmath.NewIntFromBigInt(p), nil
}

func whole(i uint64) *big.Int { return new(big.Int).SetUint64(i) }

// Share is a part of an amount in basis points, rounded down.
func Share(amount sdkmath.Int, bps uint32) sdkmath.Int {
	return amount.MulRaw(int64(bps)).QuoRaw(BasisPoints)
}

// ValidateOrderID checks an intent ID.
func ValidateOrderID(id string) error {
	if len(id) != 64 || slices.ContainsFunc([]byte(id), func(c byte) bool { return (c < '0' || c > '9') && (c < 'a' || c > 'f') }) {
		return invalid("an order ID is 64 lower-case hex digits")
	}
	return nil
}

// Validate checks a market's terms.
func (m Market) Validate(p Params) error {
	if _, _, err := pledgeway.ParseRef(m.Id, p.MaxIdLength); err != nil {
		return err
	}
	if _, err := pledgeway.Address("owner", m.Owner); err != nil {
		return err
	}
	for _, denom := range []string{m.BaseDenom, m.QuoteDenom} {
		if err := sdk.ValidateDenom(denom); err != nil {
			return invalid("%v", err)
		}
	}
	if m.BaseDenom == m.QuoteDenom {
		return invalid("a market needs two denoms")
	}
	if err := ValidateAmount("lot", m.Lot); err != nil {
		return err
	}
	if err := ValidateAmount("tick", m.Tick); err != nil {
		return err
	}
	if m.MinLots == 0 || m.MinLots > MaxLots {
		return invalid("min_lots must be 1 to %d", uint64(MaxLots))
	}
	if m.BatchBlocks == 0 || m.BatchBlocks > MaxBatchBlocks {
		return invalid("batch_blocks must be 1 to %d", MaxBatchBlocks)
	}
	return nil
}

// SameTerms reports whether two markets were created alike.
func (m Market) SameTerms(o Market) bool {
	return m.Id == o.Id && m.Owner == o.Owner && m.BaseDenom == o.BaseDenom && m.QuoteDenom == o.QuoteDenom &&
		m.Lot.Equal(o.Lot) && m.Tick.Equal(o.Tick) && m.MinLots == o.MinLots && m.BatchBlocks == o.BatchBlocks
}

// NextSequence numbers an order that enters the book.
func (m *Market) NextSequence(height int64) uint64 {
	if m.SequenceHeight != height {
		m.SequenceHeight, m.PriorSequence = height, m.LastSequence
	}
	m.LastSequence++
	return m.LastSequence
}

// Eligible is the last sequence that can trade at a height. An order takes part
// from the block after the one it arrived in, so that nobody can answer an
// order in front of a batch.
func (m Market) Eligible(height int64) uint64 {
	if m.SequenceHeight == height {
		return m.PriorSequence
	}
	return m.LastSequence
}

// Waves are the orders that the next batch looks at, by their last sequence:
// those of the run, if one goes on, and then, once batch_blocks are over, all.
func (m Market) Waves(height int64) (newest []uint64) {
	if m.RunSequence > 0 {
		newest = append(newest, m.RunSequence)
	}
	if height >= m.NextBatch() {
		newest = append(newest, m.Eligible(height))
	}
	return newest
}

// NextBatch is the first height for a batch that belongs to no run.
func (m Market) NextBatch() int64 {
	if m.LastBatch == 0 {
		return 0
	}
	return m.LastBatchHeight + int64(m.BatchBlocks)
}

// Exchange is what lots are worth at a price: the base and the quote coins.
func (m Market) Exchange(lots, price uint64) (base, quote sdk.Coin, err error) {
	b, err := product(whole(lots), m.Lot.BigInt())
	if err != nil {
		return base, quote, err
	}
	q, err := product(whole(lots), whole(price), m.Tick.BigInt())
	if err != nil {
		return base, quote, err
	}
	return sdk.Coin{Denom: m.BaseDenom, Amount: b}, sdk.Coin{Denom: m.QuoteDenom, Amount: q}, nil
}

// Legs is what an order gives and gets for lots at a price.
func (m Market) Legs(side Side, lots, price uint64) (gives, gets sdk.Coin, err error) {
	base, quote, err := m.Exchange(lots, price)
	if side == Side_SIDE_BUY {
		return quote, base, err
	}
	return base, quote, err
}

func (f FeeTerms) validate() error {
	if f.Bps > BasisPoints {
		return invalid("a fee is at most %d basis points", BasisPoints)
	}
	return nil
}

func validateFunding(vault, reservation string, p Params) error {
	if _, _, err := pledgeway.ParseRef(vault, p.MaxIdLength); err != nil {
		return err
	}
	_, _, err := pledgeway.ParseRef(reservation, p.MaxIdLength)
	return err
}

func validateBeneficiary(address string) error {
	a, err := pledgeway.Address("beneficiary", address)
	if err == nil && a.Equals(ClearingAddress()) {
		err = invalid("the clearing account cannot receive a trade")
	}
	return err
}

// Validate checks the terms of an order. The market's smallest order is not
// among them, because it can change after an order was accepted.
func (o OrderPayload) Validate(p Params) error {
	if o.Side != Side_SIDE_BUY && o.Side != Side_SIDE_SELL {
		return invalid("an order buys or sells")
	}
	if o.Lots == 0 || o.Lots > MaxLots {
		return invalid("an order has 1 to %d lots", uint64(MaxLots))
	}
	if o.MinLots > o.Lots {
		return invalid("min_lots is above the order's lots")
	}
	if o.Price == 0 || o.Price > MaxPrice {
		return invalid("a price must be 1 to %d ticks", uint64(MaxPrice))
	}
	if err := o.Fee.validate(); err != nil {
		return err
	}
	if err := validateBeneficiary(o.Beneficiary); err != nil {
		return err
	}
	return validateFunding(o.Vault, o.Reservation, p)
}

// MaxDebit is the most an order can take from its principal: all lots at the
// limit, and the fee on that.
func (o OrderPayload) MaxDebit(m Market) (sdk.Coin, error) {
	gives, gets, err := m.Legs(o.Side, o.Lots, o.Price)
	if err != nil {
		return gives, err
	}
	gives.Amount = gives.Amount.Add(Share(gives.Amount, o.Fee.Bps))
	if err := validateCoin("the total debit", gives); err != nil {
		return gives, err
	}
	return gives, validateCoin("the proceeds", gets)
}

// DecodeOrder reads the market's name from an intent's payload.
func DecodeOrder(doc intents.IntentDoc) (OrderPayload, error) {
	var o OrderPayload
	return o, pledgeway.DecodeCanonical(doc.Payload, &o)
}

// CheckOrder compares an order with the intent that carries it.
func CheckOrder(doc intents.IntentDoc, o OrderPayload, m Market, p Params) error {
	if err := o.Validate(p); err != nil {
		return err
	}
	most, err := o.MaxDebit(m)
	if err != nil {
		return err
	}
	if doc.Denom != most.Denom || doc.Quantity.IsNil() || !doc.Quantity.Equal(most.Amount) {
		return invalid("the order can cost %s and the intent does not authorize exactly that", most)
	}
	return nil
}

// IsOpen reports whether the order can still be filled, now or once it is
// resumed.
func (o Order) IsOpen() bool {
	return o.State == OrderState_ORDER_STATE_OPEN || o.State == OrderState_ORDER_STATE_SUSPENDED
}

// Left is how many lots are not filled.
func (o Order) Left() uint64 { return o.Terms.Lots - o.Filled }

// Entry is the order as the matching rules see it.
func (o Order) Entry() Entry {
	return Entry{ID: o.Id, Revision: o.Revision, Price: o.Terms.Price, Lots: o.Left(), MinLots: o.Terms.MinLots}
}

// Debited is what the order's fills took so far.
func (o Order) Debited() sdkmath.Int { return o.Spent.Add(o.Fee) }

// Rank sorts a side of the book: the best price first, then the older order.
func (o Order) Rank() uint64 {
	if o.Terms.Side == Side_SIDE_BUY {
		return MaxPrice - o.Terms.Price
	}
	return o.Terms.Price
}

// Leg is an order's part of a batch, in coins.
type Leg struct {
	Gives, Gets sdk.Coin
	// Fee is the fee on all that the order spent so far, less what it paid.
	Fee sdkmath.Int
}

// Debit is what the leg takes from the principal.
func (l Leg) Debit() sdkmath.Int { return l.Gives.Amount.Add(l.Fee) }

// Leg works out a fill and refuses one beyond the order's limits.
func (o Order) Leg(m Market, lots, price uint64) (Leg, error) {
	switch {
	case lots == 0 || lots > o.Left():
		return Leg{}, invalid("order %s has %d lots left, not %d", o.Id, o.Left(), lots)
	case lots < o.Entry().least():
		return Leg{}, invalid("order %s takes at least %d lots", o.Id, o.Entry().least())
	case o.Terms.Side == Side_SIDE_BUY && price > o.Terms.Price, o.Terms.Side == Side_SIDE_SELL && price < o.Terms.Price:
		return Leg{}, invalid("order %s does not trade at %d", o.Id, price)
	}
	gives, gets, err := m.Legs(o.Terms.Side, lots, price)
	if err != nil {
		return Leg{}, err
	}
	return Leg{gives, gets, Share(o.Spent.Add(gives.Amount), o.Terms.Fee.Bps).Sub(o.Fee)}, nil
}

// Hash is what a solver binds a settlement to.
func (r BatchResult) Hash() ([]byte, error) {
	b, err := pledgeway.SigningBytes(pledgeway.BatchResultDomain, &r)
	return pledgeway.Hash(b), err
}

// CheckQuote reads a maker's quote from its intent.
func CheckQuote(doc intents.IntentDoc, p Params) (QuotePayload, error) {
	var q QuotePayload
	if err := pledgeway.DecodeCanonical(doc.Payload, &q); err != nil {
		return q, err
	}
	if err := validateCoin("the output", sdk.Coin{Denom: doc.Denom, Amount: doc.Quantity}); err != nil {
		return q, err
	}
	if err := validateCoin("the input", q.Input); err != nil {
		return q, err
	}
	if q.Input.Denom == doc.Denom {
		return q, invalid("a quote exchanges two denoms")
	}
	if q.Taker != "" {
		if _, err := pledgeway.Address("taker", q.Taker); err != nil {
			return q, err
		}
	}
	if err := validateBeneficiary(q.Beneficiary); err != nil {
		return q, err
	}
	return q, validateFunding(q.Vault, q.Reservation, p)
}

// CheckAccept reads a taker's acceptance from its intent.
func CheckAccept(doc intents.IntentDoc, p Params) (AcceptPayload, error) {
	var a AcceptPayload
	if err := pledgeway.DecodeCanonical(doc.Payload, &a); err != nil {
		return a, err
	}
	if a.Quote != "" {
		if err := ValidateOrderID(a.Quote); err != nil {
			return a, err
		}
	}
	if err := validateCoin("the input", a.Input); err != nil {
		return a, err
	}
	if err := validateCoin("min_output", sdk.Coin{Denom: a.OutputDenom, Amount: a.MinOutput}); err != nil {
		return a, err
	}
	if a.Input.Denom == a.OutputDenom {
		return a, invalid("a trade exchanges two denoms")
	}
	if err := a.Fee.validate(); err != nil {
		return a, err
	}
	if len(a.OutputFees) > int(p.MaxOutputFees) {
		return a, errorsmod.Wrapf(pledgeway.ErrLimit, "a trade has at most %d output fees", p.MaxOutputFees)
	}
	total := uint64(0)
	for i, f := range a.OutputFees {
		if err := validateBeneficiary(f.Recipient); err != nil {
			return a, errorsmod.Wrap(err, "output fee")
		}
		if f.Bps == 0 || slices.ContainsFunc(a.OutputFees[:i], func(o OutputFee) bool { return o.Recipient == f.Recipient }) {
			return a, invalid("an output fee needs a rate and a recipient of its own")
		}
		total += uint64(f.Bps)
	}
	if total > uint64(p.MaxOutputFeeBps) {
		return a, errorsmod.Wrapf(pledgeway.ErrLimit, "output fees are at most %d basis points", p.MaxOutputFeeBps)
	}
	debit := a.Input.Amount.Add(Share(a.Input.Amount, a.Fee.Bps))
	if err := ValidateAmount("the total debit", debit); err != nil {
		return a, err
	}
	if doc.Denom != a.Input.Denom || doc.Quantity.IsNil() || !doc.Quantity.Equal(debit) {
		return a, invalid("the trade costs %s%s and the intent does not authorize exactly that", debit, a.Input.Denom)
	}
	if err := validateBeneficiary(a.Beneficiary); err != nil {
		return a, err
	}
	return a, validateFunding(a.Vault, a.Reservation, p)
}

// NewTrade puts a quote and an acceptance together, or says why they do not
// fit. Every fee is rounded down, and the net output gets the rest.
func NewTrade(quote, accept intents.Intent, q QuotePayload, a AcceptPayload) (Trade, error) {
	t := Trade{
		AcceptId: accept.Id, QuoteId: quote.Id, Taker: accept.Doc.Principal, Maker: quote.Doc.Principal, Beneficiary: a.Beneficiary,
		Input: a.Input, Gross: sdk.Coin{Denom: quote.Doc.Denom, Amount: quote.Doc.Quantity},
		Fee: Share(a.Input.Amount, a.Fee.Bps), FeeRevision: a.Fee.Revision,
	}
	switch {
	case a.Quote != "" && a.Quote != quote.Id:
		return t, errorsmod.Wrapf(pledgeway.ErrNotAllowed, "%s accepts another quote", accept.Id)
	case q.Taker != "" && q.Taker != t.Taker:
		return t, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "quote %s is not for %s", quote.Id, t.Taker)
	case !q.Input.Equal(a.Input):
		return t, errorsmod.Wrapf(pledgeway.ErrNotAllowed, "the maker wants %s and the taker gives %s", q.Input, a.Input)
	case a.OutputDenom != t.Gross.Denom:
		return t, errorsmod.Wrapf(pledgeway.ErrNotAllowed, "the maker gives %s and the taker wants %s", t.Gross.Denom, a.OutputDenom)
	}
	t.Net = t.Gross.Amount
	for _, f := range a.OutputFees {
		paid := PaidFee{Recipient: f.Recipient, Amount: Share(t.Gross.Amount, f.Bps)}
		t.OutputFees, t.Net = append(t.OutputFees, paid), t.Net.Sub(paid.Amount)
	}
	if t.Net.LT(a.MinOutput) {
		return t, errorsmod.Wrapf(pledgeway.ErrNotAllowed, "the beneficiary would get %s and not %s", t.Net, a.MinOutput)
	}
	return t, nil
}
