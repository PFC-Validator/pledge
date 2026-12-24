package types

import (
	"math/big"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	intents "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/exact"
)

func seconds(name string, value, most int64) error {
	if value <= 0 || value > most {
		return invalid("%s must be 1 to %d", name, most)
	}
	return nil
}

// Validate checks a market's terms. owner is the market's.
func (t Terms) Validate(p Params, owner string) error {
	for _, d := range []string{t.QuoteDenom, t.IndexDenom} {
		if err := sdk.ValidateDenom(d); err != nil {
			return invalid("%v", err)
		}
	}
	if t.QuoteDenom == t.IndexDenom {
		return invalid("the index and the quote must be different assets")
	}
	if !exact.Positive(t.Lot) || !exact.Positive(t.Tick) || t.Tick.GT(MaxTick) {
		return invalid("lot and tick must be positive, and tick at most 2^64")
	}
	for _, f := range []struct{ name, address string }{{"risk_authority", t.RiskAuthority}, {"settlement_authority", t.SettlementAuthority}} {
		if _, err := pledgeway.Address(f.name, f.address); err != nil {
			return err
		}
		if f.address == owner {
			return invalid("%s must be independent of the owner", f.name)
		}
	}
	if t.NoticeBlocks == 0 || t.NoticeBlocks > p.MaxNoticeBlocks {
		return invalid("notice_blocks must be 1 to %d", p.MaxNoticeBlocks)
	}
	return seconds("final_price_seconds", t.FinalPriceSeconds, MaxSeconds)
}

// Validate checks a config on its own.
func (c Config) Validate() error {
	if c.FullMarginBps == 0 || c.FullMarginBps > c.MaintenanceMarginBps || c.MaintenanceMarginBps >= c.InitialMarginBps || c.InitialMarginBps > BasisPoints {
		return invalid("the margins must ascend: 0 < full_margin_bps <= maintenance_margin_bps < initial_margin_bps <= %d", BasisPoints)
	}
	if c.CloseFactorBps == 0 || c.CloseFactorBps > BasisPoints || c.LiquidatorShareBps > BasisPoints {
		return invalid("close_factor_bps must be 1 to %d and liquidator_share_bps at most that", BasisPoints)
	}
	// Then closing a part always leaves the rest with a better margin.
	if uint64(c.LiquidationBandBps)+uint64(c.LiquidationFeeBps) > uint64(c.FullMarginBps) {
		return invalid("liquidation_band_bps and liquidation_fee_bps together must not exceed full_margin_bps")
	}
	if c.FillBandBps == 0 || c.FillBandBps > BasisPoints || c.MaxBasisBps >= BasisPoints {
		return invalid("fill_band_bps must be 1 to %d and max_basis_bps below that", BasisPoints)
	}
	if c.MaxOpenLots == 0 || c.MaxOpenLots > MaxLots || c.MaxPositionLots == 0 || c.MaxPositionLots > c.MaxOpenLots {
		return invalid("max_position_lots must be positive and at most max_open_lots, and that at most 2^48")
	}
	if !exact.NotNegative(c.MinInsurance) {
		return invalid("min_insurance must be zero or more")
	}
	if err := seconds("max_price_age_seconds", c.MaxPriceAgeSeconds, MaxSeconds); err != nil {
		return err
	}
	if err := seconds("funding_period_seconds", c.FundingPeriodSeconds, MaxSeconds); err != nil {
		return err
	}
	if err := seconds("premium_max_age_seconds", c.PremiumMaxAgeSeconds, MaxSeconds); err != nil {
		return err
	}
	// Two windows that end within one grace time could not be told apart.
	if c.FundingGraceSeconds < 0 || c.FundingGraceSeconds >= c.FundingPeriodSeconds {
		return invalid("funding_grace_seconds must be zero or more and less than funding_period_seconds")
	}
	if c.FundingShareBps > BasisPoints || c.MaxFundingBps > c.MaintenanceMarginBps {
		return invalid("funding_share_bps must be at most %d and max_funding_bps at most maintenance_margin_bps", BasisPoints)
	}
	return nil
}

// Commitment identifies exact rules of a market.
func Commitment(chainID, market string, terms Terms, config Config) ([]byte, error) {
	b, err := pledgeway.SigningBytes(pledgeway.PerpetualMarketDomain, &MarketBinding{ChainId: chainID, Market: market, Terms: terms, Config: config})
	if err != nil {
		return nil, err
	}
	return pledgeway.Hash(b), nil
}

// Contract is the denom of a market's orders.
func Contract(market string) string { return ContractPrefix + market }

// Value is what some lots cost at a price.
func (t Terms) Value(lots, price uint64) sdkmath.Int {
	return sdkmath.NewIntFromUint64(lots).Mul(sdkmath.NewIntFromUint64(price)).Mul(t.Tick)
}

// Index turns a price of one base unit into ticks for a lot, rounded down. It
// is false for a price that the market cannot express.
func (t Terms) Index(mantissa sdkmath.Int, scale uint32) (uint64, bool) {
	n := new(big.Int).Mul(mantissa.BigInt(), t.Lot.BigInt())
	n.Quo(n, new(big.Int).Mul(exact.Pow10(scale).BigInt(), t.Tick.BigInt()))
	if n.Sign() <= 0 || n.Cmp(big.NewInt(MaxPrice)) > 0 {
		return 0, false
	}
	return n.Uint64(), true
}

// Mark is the price at which risk is measured: the index and the last window's
// average premium within its bound. It is not reliable when that premium is
// beyond the bound.
func (m Market) Mark(index uint64) (mark uint64, reliable bool) {
	bound := int64(index) * int64(m.Config.MaxBasisBps) / BasisPoints
	basis := max(-bound, min(bound, m.Basis))
	return uint64(int64(index) + basis), basis == m.Basis
}

// Owed is what the market's custody must hold.
func (m Market) Owed() sdkmath.Int { return m.Margin.Add(m.Pool).Add(m.Insurance) }

// PriceDeadline is until when a market that ended waits for a final price.
func (m Market) PriceDeadline() int64 { return m.EndedUnixTime + m.Terms.FinalPriceSeconds }

// Near reports whether a price is within a band around the mark.
func Near(price, mark uint64, bandBps uint32) bool {
	return !Below(price, mark, bandBps) && !Above(price, mark, bandBps)
}

// Below and Above report whether a price is beyond one end of a band.
func Below(price, mark uint64, bandBps uint32) bool {
	return price*BasisPoints < mark*uint64(BasisPoints-bandBps)
}

func Above(price, mark uint64, bandBps uint32) bool {
	return price*BasisPoints > mark*uint64(BasisPoints+bandBps)
}

// AddPremium adds the last trade's premium for the time until a moment.
func (m *Market) AddPremium(until int64) {
	if end := min(until, m.PremiumUnixTime+m.Config.PremiumMaxAgeSeconds); m.PremiumUnixTime > 0 && end > m.SummedUnixTime {
		m.PremiumSum = m.PremiumSum.Add(sdkmath.NewInt(m.Premium).MulRaw(end - m.SummedUnixTime))
	}
	m.SummedUnixTime = max(m.SummedUnixTime, until)
}

// SkipWindows ends n windows without a payment.
func (m *Market) SkipWindows(n uint64) {
	m.Epoch += n
	m.EpochUnixTime += int64(n) * m.Config.FundingPeriodSeconds
	m.PremiumSum, m.SummedUnixTime, m.Basis = sdkmath.ZeroInt(), max(m.SummedUnixTime, m.EpochUnixTime), 0
}

// EndWindow ends one window and returns what each long lot pays to each short
// lot. All rounding is in here, once for the market: a payment is a whole
// number of units for a lot, and the fraction is carried into the next window.
// What the positions pay is a multiple of it, and adds up to zero.
func (m *Market) EndWindow(index uint64) sdkmath.Int {
	c, start := m.Config, m.EpochUnixTime
	m.AddPremium(start + c.FundingPeriodSeconds)
	// A new config can end a window sooner than it was measured for.
	sum, measured := m.PremiumSum, m.SummedUnixTime-start
	m.SkipWindows(1)
	m.Basis = sum.QuoRaw(measured).Int64()
	due := sum.Mul(m.Terms.Tick).MulRaw(int64(c.FundingShareBps)).Mul(carryScale).Quo(sdkmath.NewInt(measured).MulRaw(BasisPoints))
	most := m.Terms.Value(1, index).MulRaw(int64(c.MaxFundingBps)).Mul(carryScale).QuoRaw(BasisPoints)
	due = sdkmath.MaxInt(most.Neg(), sdkmath.MinInt(most, due)).Add(m.FundingCarry)
	payment := due.Quo(carryScale)
	m.FundingCarry = due.Sub(payment.Mul(carryScale))
	m.FundingIndex = m.FundingIndex.Add(payment)
	return payment
}

// Realize moves a result out of a position's cost. A profit becomes a claim. A
// loss is taken from the claim and then from the margin, which goes to the
// pool. It returns the loss that is left.
func (m *Market) Realize(p *Position, amount sdkmath.Int) (shortfall sdkmath.Int) {
	p.Realized = p.Realized.Add(amount)
	if !amount.IsNegative() {
		p.Claim, m.Claims = p.Claim.Add(amount), m.Claims.Add(amount)
		return sdkmath.ZeroInt()
	}
	loss := amount.Neg()
	netted := sdkmath.MinInt(loss, p.Claim)
	p.Claim, m.Claims, loss = p.Claim.Sub(netted), m.Claims.Sub(netted), loss.Sub(netted)
	paid := sdkmath.MinInt(loss, p.Margin)
	p.Margin, m.Margin, m.Pool = p.Margin.Sub(paid), m.Margin.Sub(paid), m.Pool.Add(paid)
	return loss.Sub(paid)
}

// Absorb covers a loss from the insurance and records what is left of it.
func (m *Market) Absorb(shortfall sdkmath.Int) (draw, deficit sdkmath.Int) {
	draw = sdkmath.MinInt(shortfall, m.Insurance)
	deficit = shortfall.Sub(draw)
	m.Insurance, m.InsuranceDrawn, m.Pool = m.Insurance.Sub(draw), m.InsuranceDrawn.Add(draw), m.Pool.Add(draw)
	m.Deficit = m.Deficit.Add(deficit)
	return draw, deficit
}

// PayClaim turns as much of a claim into margin as the pool has. While a
// market is active it has no deficit, so the pool falls short only by losses
// that are not realized yet.
func (m *Market) PayClaim(p *Position) {
	if m.Lifecycle == Lifecycle_LIFECYCLE_ACTIVE {
		m.pay(p, sdkmath.MinInt(p.Claim, m.Pool))
	}
}

func (m *Market) pay(p *Position, amount sdkmath.Int) {
	p.Claim, m.Claims, m.Pool = p.Claim.Sub(amount), m.Claims.Sub(amount), m.Pool.Sub(amount)
	p.Margin, m.Margin = p.Margin.Add(amount), m.Margin.Add(amount)
}

// Charge takes a fee out of a position's margin.
func (m *Market) Charge(p *Position, fee sdkmath.Int) {
	p.Margin, m.Margin, p.Fees = p.Margin.Sub(fee), m.Margin.Sub(fee), p.Fees.Add(fee)
}

// Settle fixes the part of its claim that every trader gets. Insurance that
// arrived after a loss still covers it.
func (m *Market) Settle() {
	late := sdkmath.MinInt(m.Insurance, m.Deficit)
	m.Deficit = m.Deficit.Sub(late)
	m.Insurance, m.InsuranceDrawn, m.Pool = m.Insurance.Sub(late), m.InsuranceDrawn.Add(late), m.Pool.Add(late)
	m.SettledPool, m.SettledClaims, m.Lifecycle = m.Pool, m.Claims, Lifecycle_LIFECYCLE_SETTLED
}

// PaySettled pays a claim its part, rounded down, and gives up the rest. What
// rounding left goes to the insurance with the last claim.
func (m *Market) PaySettled(p *Position) {
	if !p.Claim.IsPositive() {
		return
	}
	part := exact.MulDiv(p.Claim, m.SettledPool, m.SettledClaims)
	m.pay(p, part)
	m.Claims, m.Haircut, p.Claim = m.Claims.Sub(p.Claim), m.Haircut.Add(p.Claim), sdkmath.ZeroInt()
	if m.Claims.IsZero() {
		m.Dust, m.Insurance, m.Pool = m.Pool, m.Insurance.Add(m.Pool), sdkmath.ZeroInt()
	}
}

// DecodeOrder reads and checks the signed terms of an order.
func DecodeOrder(doc intents.IntentDoc) (OrderPayload, error) {
	var o OrderPayload
	if err := pledgeway.DecodeCanonical(doc.Payload, &o); err != nil {
		return o, pledgeway.Terminal(err)
	}
	if _, _, err := pledgeway.ParseRef(o.Market, Ceilings().MaxIdLength); err != nil {
		return o, pledgeway.Terminal(err)
	}
	switch {
	case doc.Denom != Contract(o.Market):
		return o, pledgeway.Terminal(invalid("the denom of an order for market %s is %s", o.Market, Contract(o.Market)))
	case doc.Quantity.IsNil() || !doc.Quantity.IsPositive() || doc.Quantity.GT(sdkmath.NewInt(MaxLots)):
		return o, pledgeway.Terminal(invalid("an order has 1 to 2^48 lots"))
	case o.Side != Side_SIDE_BUY && o.Side != Side_SIDE_SELL:
		return o, pledgeway.Terminal(invalid("unknown side %s", o.Side))
	case o.Price == 0 || o.Price > MaxPrice || o.MarketVersion == 0 || o.Fee.Bps > BasisPoints:
		return o, pledgeway.Terminal(invalid("price must be 1 to 2^48, market_version positive and the fee at most %d", BasisPoints))
	}
	return o, nil
}
