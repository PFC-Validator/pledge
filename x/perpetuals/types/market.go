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
	// With less, too many sales in a row would be needed to save a position.
	if c.CloseFactorBps < MinCloseFactorBps || c.CloseFactorBps > BasisPoints || c.LiquidatorShareBps > BasisPoints {
		return invalid("close_factor_bps must be %d to %d and liquidator_share_bps at most that", MinCloseFactorBps, BasisPoints)
	}
	// Above it, closing a part always leaves the rest with a better margin. Below
	// it nothing is saved by closing only a part.
	if uint64(c.LiquidationBandBps)+uint64(c.LiquidationFeeBps) != uint64(c.FullMarginBps) {
		return invalid("full_margin_bps must be liquidation_band_bps and liquidation_fee_bps together")
	}
	if c.FillBandBps == 0 || c.FillBandBps > BasisPoints {
		return invalid("fill_band_bps must be 1 to %d", BasisPoints)
	}
	// Trades decide these two, and must not decide over a position.
	if c.MaxBasisBps > c.MaintenanceMarginBps/4 || c.MaxFundingBps > c.MaintenanceMarginBps/4 || c.FundingShareBps > BasisPoints {
		return invalid("max_basis_bps and max_funding_bps must be at most a quarter of maintenance_margin_bps, and funding_share_bps at most %d", BasisPoints)
	}
	if c.MinVolumeBps == 0 || c.MinVolumeBps > MaxVolumeBps {
		return invalid("min_volume_bps must be 1 to %d", MaxVolumeBps)
	}
	if c.MinPremiumLots > MaxLots {
		return invalid("min_premium_lots must be at most 2^48")
	}
	if c.MaxOpenLots == 0 || c.MaxOpenLots > MaxLots || c.MaxPositionLots == 0 || c.MaxPositionLots > c.MaxOpenLots || c.MinPositionLots > c.MaxPositionLots {
		return invalid("min_position_lots must be at most max_position_lots, that positive and at most max_open_lots, and that at most 2^48")
	}
	if !exact.NotNegative(c.MinInsurance) || !exact.NotNegative(c.LiquidationCost) {
		return invalid("min_insurance and liquidation_cost must be zero or more")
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
	return nil
}

// SafePositionLots is the least min_position_lots with which the liquidator's
// share of the fee on the smallest sale pays for its gas, also once the index is
// half of what it is. It is false when the liquidator gets nothing.
func (c Config) SafePositionLots(t Terms, index uint64) (sdkmath.Int, bool) {
	parts := sdkmath.NewInt(int64(c.LiquidationFeeBps)).MulRaw(int64(c.LiquidatorShareBps))
	if !parts.IsPositive() {
		return sdkmath.Int{}, false
	}
	sale := exact.MulDivUp(c.LiquidationCost, sdkmath.NewInt(2*BasisPoints*BasisPoints), t.Value(1, index).Mul(parts))
	// The smallest sale is the part of the smallest position that the close
	// factor allows, rounded up.
	return sale.SubRaw(1).MulRaw(BasisPoints).QuoRaw(int64(c.CloseFactorBps)).AddRaw(1), true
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

// Mark is the index and the last window's premium within its bound. It is not
// reliable when the trades were further away than the bound. A liquidation needs
// both prices, so moving the mark can only delay one, and costs its trader more
// than the same margin would.
func (m Market) Mark(index uint64) (mark uint64, reliable bool) {
	return uint64(int64(index) + m.above(index).Quo(m.Terms.Tick).Int64()), !m.Unreliable
}

// above is how far the mark of one lot is above the index, in quote units.
func (m Market) above(index uint64) sdkmath.Int {
	measured := m.Basis
	if m.LongLots > m.BasisLots {
		measured = measured.Mul(sdkmath.NewIntFromUint64(m.BasisLots)).Quo(sdkmath.NewIntFromUint64(m.LongLots))
	}
	return within(measured, Share(m.Terms.Value(1, index), m.Config.MaxBasisBps))
}

// Share is a part of an amount, rounded towards zero.
func Share(amount sdkmath.Int, bps uint32) sdkmath.Int {
	return amount.MulRaw(int64(bps)).QuoRaw(BasisPoints)
}

// within limits a signed number to a distance from zero.
func within(a, most sdkmath.Int) sdkmath.Int {
	return sdkmath.MaxInt(most.Neg(), sdkmath.MinInt(most, a))
}

// Owed is what the market's custody must hold.
func (m Market) Owed() sdkmath.Int { return m.Margin.Add(m.Pool).Add(m.Insurance) }

// PriceDeadline is until when a market that ended waits for a final price.
func (m Market) PriceDeadline() int64 { return m.EndedUnixTime + m.Terms.FinalPriceSeconds }

// Near reports whether a price is within a band around the index.
func Near(price, index uint64, bandBps uint32) bool {
	return price*BasisPoints >= index*uint64(BasisPoints-bandBps) && price*BasisPoints <= index*uint64(BasisPoints+bandBps)
}

// AddTrade counts a trade for the current window. fee is the smaller one of its
// two sides, and bounds both what the trade is worth above the index and the
// value that counts as volume. A trade without a fee counts for nothing.
//
// This is why it cannot pay to trade with oneself. A trade changes what a
// window moves between longs and shorts by little more than half of fee: once by
// its own premium and once by its weight among the others. It costs two of fee.
func (m *Market) AddTrade(lots, price, index uint64, fee sdkmath.Int, feeBps uint32, now int64) {
	if !fee.IsPositive() {
		return
	}
	premium := m.Terms.Value(lots, 1).MulRaw(int64(price) - int64(index))
	m.WindowPremium = m.WindowPremium.Add(within(premium, fee.QuoRaw(4)))
	m.WindowDistance = m.WindowDistance.Add(premium)
	paidFor := exact.MulDiv(fee, sdkmath.NewInt(BasisPoints), sdkmath.NewInt(int64(feeBps)))
	m.WindowValue = m.WindowValue.Add(sdkmath.MinInt(paidFor, m.Terms.Value(lots, price)))
	m.PremiumUnixTime = now
}

// SkipWindows ends n windows without a payment.
func (m *Market) SkipWindows(n uint64) {
	m.Epoch += n
	m.EpochUnixTime += int64(n) * m.Config.FundingPeriodSeconds
	m.Basis, m.BasisLots = sdkmath.ZeroInt(), 0
	zero := sdkmath.ZeroInt()
	m.WindowPremium, m.WindowDistance, m.WindowValue, m.WindowLots, m.Unreliable = zero, zero, zero, m.LongLots, false
}

// measure returns the current window's premium for each open lot, in quote
// units times carryScale. Only the volume beyond the floor counts, so that no
// single trade is what makes a window count, and it counts up to the open
// interest, so that opening more lots does not thin it out. It is false without
// such volume.
func (m Market) measure(index uint64) (sdkmath.Int, bool) {
	lots := sdkmath.NewIntFromUint64(m.WindowLots)
	floor := sdkmath.MaxInt(sdkmath.NewIntFromUint64(m.Config.MinPremiumLots),
		exact.MulDivUp(lots, sdkmath.NewInt(int64(m.Config.MinVolumeBps)), sdkmath.NewInt(BasisPoints)))
	beyond := m.WindowValue.Sub(floor.Mul(m.Terms.Value(1, index)))
	if m.WindowLots == 0 || !beyond.IsPositive() {
		return sdkmath.ZeroInt(), false
	}
	beyond = sdkmath.MinInt(beyond, m.Terms.Value(m.WindowLots, index))
	each := exact.MulDiv(m.WindowPremium.Abs().Mul(carryScale), beyond, m.WindowValue.Mul(lots))
	if m.WindowPremium.IsNegative() {
		each = each.Neg()
	}
	return each, true
}

// EndWindow ends one window and returns what each long lot pays to each short
// lot, and whether there was enough volume for a payment. All rounding is in
// here, once for the market: a payment is a whole number of units for a lot, and
// the fraction is carried into the next window. What the positions pay is a
// multiple of it, and adds up to zero.
func (m *Market) EndWindow(index uint64) (payment sdkmath.Int, counted bool) {
	c, lots := m.Config, m.WindowLots
	each, counted := m.measure(index)
	far := m.WindowDistance.Abs().GT(Share(m.WindowValue, c.MaxBasisBps))
	m.SkipWindows(1)
	if !counted {
		return sdkmath.ZeroInt(), false
	}
	m.Basis, m.BasisLots, m.Unreliable = each.Quo(carryScale), lots, far
	due := within(Share(each, c.FundingShareBps), Share(m.Terms.Value(1, index).Mul(carryScale), c.MaxFundingBps)).Add(m.FundingCarry)
	payment = due.Quo(carryScale)
	m.FundingCarry = due.Sub(payment.Mul(carryScale))
	m.FundingIndex = m.FundingIndex.Add(payment)
	return payment, true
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

// Due is the fee for everything an order has traded, less what was waived. So
// the way it is split into fills does not matter.
func (o Order) Due(t Terms) sdkmath.Int {
	return exact.MulDiv(o.Value.Sub(o.Waived).Mul(t.Tick), sdkmath.NewInt(int64(o.Terms.Fee.Bps)), sdkmath.NewInt(BasisPoints))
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
