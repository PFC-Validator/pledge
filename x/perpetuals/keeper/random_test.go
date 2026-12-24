package keeper_test

import (
	"fmt"
	"math/big"
	"math/rand"
	"os"
	"strconv"
	"testing"

	"github.com/terra-money/core/v2/x/perpetuals/types"
	"github.com/terra-money/core/v2/x/pledgeway/markettest"
	"github.com/terra-money/core/v2/x/vaults/vaultstest"
)

// model is a market without positions, costs, claims or an index. A trader is
// a number of lots and an exact amount of money, which may be less than zero.
// Every trade and every funding payment is booked at once.
type model struct {
	cash, lots, wallet map[string]int64
	insurance, deficit int64
	fees, keeper       int64

	period, grace    int64
	start            int64 // of the current window
	epochs           uint64
	index            int64
	trades           []premium // of the current window
	most             int64     // open lots in the current window
	owed             *big.Rat  // funding for one lot, never rounded
	paid             int64
	basis            *big.Rat // the last window's premium for each of spread lots
	spread           int64
	windows, skipped int
}

// premium is a trade: its value and what that is above the index, and the
// smaller one of its fees.
type premium struct{ value, above, fee int64 }

func (m *model) open() (lots int64) {
	for _, l := range m.lots {
		lots += max(0, l)
	}
	return lots
}

func (m *model) count(p premium) {
	m.most = max(m.most, m.open())
	if p.fee > 0 {
		m.trades = append(m.trades, p)
	}
}

// whole drops the fraction, towards zero, as the market does.
func whole(r *big.Rat) *big.Rat { return new(big.Rat).SetInt(new(big.Int).Quo(r.Num(), r.Denom())) }

func clamp(r *big.Rat, most *big.Rat) *big.Rat {
	least := new(big.Rat).Neg(most)
	if r.Cmp(most) > 0 {
		return most
	} else if r.Cmp(least) < 0 {
		return least
	}
	return r
}

// average is the premium of the window for one lot. It is nil without enough
// volume.
func (m *model) average(price int64, c types.Config) *big.Rat {
	above, value := int64(0), int64(0)
	for _, p := range m.trades {
		above += max(-p.fee/4, min(p.fee/4, p.above))
		value += min(p.value, p.fee*10_000/feeBps)
	}
	floor := max(int64(c.MinPremiumLots), (m.most*int64(c.MinVolumeBps)+9_999)/10_000) * price * tick
	if m.most == 0 || value <= floor {
		return nil
	}
	rate := big.NewRat(above, value)
	return rate.Mul(rate, big.NewRat(min(value-floor, m.most*price*tick), m.most))
}

// lenient is what one lot of a position is worth at the index or the mark,
// whichever is better for the position.
func (m *model) lenient(who string, price int64, c types.Config) *big.Rat {
	each := big.NewRat(price*tick, 1)
	if open := m.open(); m.basis != nil && open > 0 {
		above := whole(new(big.Rat).Mul(whole(m.basis), big.NewRat(m.spread, max(m.spread, open))))
		above = clamp(above, whole(big.NewRat(price*tick*int64(c.MaxBasisBps), 10_000)))
		if above.Sign() > 0 == (m.lots[who] > 0) {
			each.Add(each, above)
		}
	}
	return each
}

// lacking is how many units a position is short of its maintenance margin.
func (m *model) lacking(who string, price int64, c types.Config) *big.Rat {
	lots, each := m.lots[who], m.lenient(who, price, c)
	needs := new(big.Rat).Mul(each, big.NewRat(max(lots, -lots)*int64(c.MaintenanceMarginBps), 10_000))
	return needs.Sub(needs, new(big.Rat).Add(big.NewRat(m.cash[who], 1), new(big.Rat).Mul(each, big.NewRat(lots, 1))))
}

// block ends the windows whose time has come, one after the other.
func (m *model) block(f *fixture, now, price, observed int64, c types.Config) {
	usable := price > 0 && now-observed <= c.MaxPriceAgeSeconds
	for m.start+m.period <= now {
		end := m.start + m.period
		last := end+m.period > now
		if last && now-end <= m.grace && !usable {
			return
		}
		m.epochs++
		if !last || now-end > m.grace {
			m.skipped++
			m.start, m.trades, m.most, m.basis = end, nil, m.open(), nil
			continue
		}
		m.basis, m.spread = m.average(price, c), m.most
		if m.basis != nil {
			rate := new(big.Rat).Mul(m.basis, big.NewRat(int64(c.FundingShareBps), 10_000))
			m.owed.Add(m.owed, clamp(rate, big.NewRat(price*tick*int64(c.MaxFundingBps), 10_000)))
			m.windows++
		}
		m.start, m.trades, m.most = end, nil, m.open()
		// The market pays whole units. It must never be a whole unit away from
		// what is owed since the beginning.
		index := f.market(mkt).Market.FundingIndex.Int64()
		off := new(big.Rat).Sub(m.owed, big.NewRat(index, 1))
		f.True(off.Abs(off).Cmp(big.NewRat(1_000_001, 1_000_000)) < 0, "%d paid of %s", index, m.owed.FloatString(6))
		sum := int64(0)
		for who, lots := range m.lots {
			m.cash[who] -= lots * (index - m.paid)
			sum += lots * (index - m.paid)
		}
		f.Zero(sum)
		m.paid = index
	}
}

func (m *model) equity(who string, price int64) int64 { return m.cash[who] + m.lots[who]*price*tick }

func (m *model) value(who string, price int64) int64 {
	return max(m.lots[who], -m.lots[who]) * price * tick
}

func runs(standard int) int {
	if v, err := strconv.Atoi(os.Getenv("PLEDGE_LONG_RUNS")); err == nil && v > 0 {
		return v
	}
	return standard
}

// TestAgainstExactModel runs a market through random trades, funding, price
// jumps, outages, liquidations and restarts to its end, and compares every
// amount with the model after every step.
func TestAgainstExactModel(t *testing.T) {
	seen := map[string]int{}
	for seed := range runs(12) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { compare(t, int64(seed), 700, seen) })
	}
	t.Log(seen)
	for _, what := range []string{"trade", "stale reduction", "liquidation", "shortfall", "deficit", "loss settled", "withdrawal", "paid window", "skipped window", "restart", "claim cut"} {
		if seen[what] == 0 {
			t.Errorf("the runs never had a %s", what)
		}
	}
}

func compare(t *testing.T, seed int64, steps int, seen map[string]int) {
	f, r := empty(t), rand.New(rand.NewSource(seed))
	c := config()
	c.LiquidationBandBps, c.LiquidationFeeBps, c.FullMarginBps = 150, 100, 250
	c.FundingShareBps = uint32(1 + r.Intn(10_000))
	c.MinInsurance = n(0)
	fund := []int64{0, 500_000, 20_000_000}[seed%3]
	price := int64(10_000)
	res := f.create(mkt, idx, c)
	f.quote(price)
	m := &model{cash: map[string]int64{}, lots: map[string]int64{}, wallet: map[string]int64{}, period: c.FundingPeriodSeconds, grace: c.FundingGraceSeconds,
		owed: new(big.Rat), index: price, insurance: fund}
	if fund > 0 {
		f.NoError(f.insure(mkt, fund))
	}
	f.NoError(f.activate(mkt, res.Commitment))
	params := types.DefaultParams()
	params.MaxBlockCloses = 2
	_, err := f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: gov, Params: params})
	f.NoError(err)
	m.start = f.ctx.BlockTime().Unix()

	var people []account
	for i := range 7 {
		a := vaultstest.NewAccount(fmt.Sprint("trader", i))
		people = append(people, a)
		// The fixture's accounts are the source, so that the total stays.
		f.NoError(f.bank.SendCoins(f.ctx, markettest.Addr(alice.Addr), markettest.Addr(a.Addr), sdkCoins(100_000_000)))
		m.wallet[a.Addr] = 100_000_000
	}
	observed, outage, communityHad := f.ctx.BlockTime().Unix(), false, f.balance(community)
	type half struct {
		id         string
		who        account
		side       types.Side
		left       uint64
		limit      uint64
		value, fee int64
	}
	var orders []*half
	order := func(a account, side types.Side, lots, limit uint64) *half {
		for _, o := range orders {
			if o.who.Addr == a.Addr && o.side == side && o.left >= lots && (side == types.Side_SIDE_BUY && o.limit >= limit || side == types.Side_SIDE_SELL && o.limit <= limit) {
				return o
			}
		}
		// Some orders are larger than their first fill.
		total := lots + uint64(r.Intn(3))*lots
		o := &half{id: f.order(a, mkt, side, total, limit), who: a, side: side, left: total, limit: limit}
		orders = append(orders, o)
		return o
	}
	// book does to an order and its trader what a fill does.
	book := func(o *half, lots, at int64) (fee int64) {
		if o.side == types.Side_SIDE_SELL {
			m.lots[o.who.Addr] -= lots
			m.cash[o.who.Addr] += lots * at * tick
		} else {
			m.lots[o.who.Addr] += lots
			m.cash[o.who.Addr] -= lots * at * tick
		}
		o.left, o.value = o.left-uint64(lots), o.value+lots*at*tick
		fee = o.value*feeBps/10_000 - o.fee
		o.fee += fee
		m.cash[o.who.Addr] -= fee
		m.fees += fee
		return fee
	}
	fresh := func() bool { return f.ctx.BlockTime().Unix()-observed <= c.MaxPriceAgeSeconds }
	check := func(step int) {
		now := f.market(mkt)
		f.True(now.Owed.Equal(now.Held), "step %d: custody has %s and owes %s", step, now.Held, now.Owed)
		f.EqualValues(m.insurance, now.Market.Insurance.Int64(), "step %d", step)
		f.EqualValues(m.deficit, now.Market.Deficit.Int64(), "step %d", step)
		if now.Market.Lifecycle == types.Lifecycle_LIFECYCLE_ACTIVE {
			f.Equal(m.epochs, now.Market.Epoch, "step %d", step)
		}
		all, open := int64(0), int64(0)
		for _, a := range people {
			all, open = all+m.cash[a.Addr], open+m.lots[a.Addr]
			f.Equal(m.wallet[a.Addr], f.balance(a.Addr), "step %d", step)
			res, err := f.qry.Position(f.ctx, &types.QueryPositionRequest{Market: mkt, Trader: a.Addr})
			if err != nil {
				f.Zero(m.cash[a.Addr], "step %d", step)
				f.Zero(m.lots[a.Addr], "step %d", step)
				continue
			}
			p := res.Position
			f.Equal(m.lots[a.Addr], p.Lots, "step %d", step)
			f.EqualValues(m.cash[a.Addr], p.Margin.Add(p.Claim).Sub(p.Cost).Int64(), "step %d: the money of %s", step, a.Addr)
			if res.Priced {
				f.EqualValues(m.equity(a.Addr, m.index), res.Equity.Int64(), "step %d", step)
				if now.Market.Lifecycle == types.Lifecycle_LIFECYCLE_ACTIVE {
					f.Equal(p.Lots != 0 && m.lacking(a.Addr, m.index, c).Sign() > 0, res.Liquidatable, "step %d", step)
				}
			}
		}
		f.Zero(open, "step %d", step)
		// What the traders have together is their margin and what the pool has
		// or lacks. No profit exists that nobody paid.
		f.EqualValues(all, now.Market.Margin.Add(now.Market.Pool).Add(now.Market.Deficit).Int64(), "step %d", step)
		f.Equal(m.fees, f.balance(community)-communityHad, "step %d", step)
		f.Equal(m.keeper, f.balance(keep), "step %d", step)
	}
	ended := func() bool { return f.market(mkt).Market.Lifecycle != types.Lifecycle_LIFECYCLE_ACTIVE }

	for step := 0; step < steps && !ended(); step++ {
		a, b := people[r.Intn(len(people))], people[r.Intn(len(people))]
		switch op := r.Intn(100); {
		case op < 12:
			amount := 1 + r.Int63n(2_000_000)
			if m.wallet[a.Addr] < amount {
				continue
			}
			f.NoError(f.deposit(a, mkt, amount))
			m.wallet[a.Addr], m.cash[a.Addr] = m.wallet[a.Addr]-amount, m.cash[a.Addr]+amount
		case op < 20:
			amount := r.Int63n(200_000)
			if r.Intn(10) == 0 {
				amount = 0
			}
			got, err := f.withdraw(a, mkt, amount)
			if err != nil {
				continue
			}
			m.wallet[a.Addr], m.cash[a.Addr] = m.wallet[a.Addr]+got, m.cash[a.Addr]-got
			if m.lots[a.Addr] != 0 {
				f.GreaterOrEqual(m.equity(a.Addr, m.index)*10_000, m.value(a.Addr, m.index)*int64(c.InitialMarginBps), "step %d", step)
			}
			f.True(m.lots[a.Addr] != 0 || m.cash[a.Addr] >= 0, "step %d", step)
			seen["withdrawal"]++
		case op < 60:
			if a.Addr == b.Addr {
				continue
			}
			lots := 1 + r.Int63n(40)
			if s := -m.lots[a.Addr]; s > 0 && r.Intn(2) == 0 {
				lots = s
			}
			at := max(1, price+price*int64(r.Intn(401)-200)/10_000)
			buy, sell := order(a, types.Side_SIDE_BUY, uint64(lots), uint64(at)), order(b, types.Side_SIDE_SELL, uint64(lots), uint64(at))
			reducing := m.lots[a.Addr] <= -lots && m.lots[b.Addr] >= lots
			usable := fresh()
			_, err := f.settle(mkt, types.Match{FillId: f.op(), Lots: uint64(lots), Price: uint64(at), BuyOrder: buy.id, SellOrder: sell.id})
			if err != nil {
				continue
			}
			f.True(usable || reducing, "step %d: opened without a price", step)
			if !usable {
				seen["stale reduction"]++
			}
			paid := min(book(buy, lots, at), book(sell, lots, at))
			if !usable {
				paid = 0
			}
			m.count(premium{lots * at * tick, lots * (at - m.index) * tick, paid})
			seen["trade"]++
		case op < 70:
			var who *account
			var amount int64
			at, lacks := m.index, new(big.Rat)
			if fresh() {
				for i, x := range people {
					if s := m.lots[x.Addr]; s != 0 && m.lacking(x.Addr, at, c).Sign() > 0 {
						who, amount = &people[i], max(s, -s)
						worth := new(big.Rat).Mul(m.lenient(x.Addr, at, c), big.NewRat(amount, 10_000))
						lacks = whole(new(big.Rat).Quo(m.lacking(x.Addr, at, c), worth))
						if m.equity(x.Addr, at)*10_000 > m.value(x.Addr, at)*int64(c.FullMarginBps) {
							amount = (amount*int64(c.CloseFactorBps) + 9_999) / 10_000
						}
						break
					}
				}
			}
			// The one with the most money takes over.
			for _, x := range people {
				if m.cash[x.Addr] > m.cash[b.Addr] {
					b = x
				}
			}
			if who == nil || who.Addr == b.Addr {
				continue
			}
			if r.Intn(3) == 0 {
				amount = 1 + r.Int63n(amount)
			}
			side := types.Side_SIDE_BUY
			bps, _ := lacks.Float64()
			slip := at * int64(r.Intn(1+max(0, min(150, int(bps)-100)))) / 10_000
			before := m.equity(who.Addr, at)
			if m.lots[who.Addr] > 0 {
				at -= slip
			} else {
				at, side = at+slip, types.Side_SIDE_SELL
			}
			if at < 1 {
				continue
			}
			o := order(b, side, uint64(amount), uint64(at))
			res, err := f.msg.Liquidate(f.ctx, &types.MsgLiquidate{Liquidator: keep, OperationId: f.op(), Market: mkt, Trader: who.Addr, OrderId: o.id, Lots: uint64(amount), Price: uint64(at)})
			if err != nil {
				continue
			}
			l := res.Liquidation
			f.Equal(before, l.Equity.Int64(), "step %d", step)
			f.EqualValues(m.index, l.Index)
			book(o, amount, at)
			if side == types.Side_SIDE_SELL {
				amount = -amount
			}
			m.lots[who.Addr] -= amount
			m.cash[who.Addr] += amount * at * tick
			short := l.Shortfall.Int64()
			if short > 0 {
				f.Negative(before, "step %d", step)
				f.LessOrEqual(short, -m.equity(who.Addr, at), "step %d", step)
				seen["shortfall"]++
			}
			if m.lots[who.Addr] == 0 {
				f.Equal(max(0, -m.cash[who.Addr]), short, "step %d", step)
			}
			draw := min(short, m.insurance)
			m.cash[who.Addr] += short
			m.insurance, m.deficit = m.insurance-draw, m.deficit+short-draw
			penalty := l.InsuranceFee.Add(l.LiquidatorFee).Int64()
			f.LessOrEqual(penalty, max(amount, -amount)*m.index*tick*min(int64(c.LiquidationFeeBps), int64(bps)+1)/10_000)
			m.cash[who.Addr] -= penalty
			m.count(premium{})
			m.insurance, m.keeper = m.insurance+l.InsuranceFee.Int64(), m.keeper+l.LiquidatorFee.Int64()
			seen["liquidation"]++
		case op < 74:
			if _, err := f.msg.SettleLoss(f.ctx, &types.MsgSettleLoss{Signer: keep, Market: mkt, Trader: a.Addr}); err == nil {
				seen["loss settled"]++
			}
		case op < 75:
			f.restart()
			seen["restart"]++
		case op < 76:
			outage = !outage && r.Intn(3) == 0
		default:
			f.advanceWith([]int64{5, 5, 5, 30, 30, 30, 300, 900, 2_000, 9_000}[r.Intn(10)], func() {
				if outage {
					return
				}
				switch r.Intn(25) {
				case 0:
					price = max(50, price*int64(60+r.Intn(80))/100)
				default:
					price = max(50, price*int64(9_900+r.Intn(201))/10_000)
				}
				f.quote(price)
				observed = f.ctx.BlockTime().Unix()
			})
			m.index = price
			m.block(f, f.ctx.BlockTime().Unix(), price, observed, c)
		}
		check(step)
	}
	seen["paid window"] += m.windows
	seen["skipped window"] += m.skipped
	if m.deficit > 0 {
		seen["deficit"]++
	}
	f.sound()
	finish(f, r, m, people, price, seen, check)
}

// finish ends the market, pays everyone and leaves custody empty.
func finish(f *fixture, r *rand.Rand, m *model, people []account, price int64, seen map[string]int, check func(int)) {
	if f.market(mkt).Market.Lifecycle == types.Lifecycle_LIFECYCLE_ACTIVE {
		_, err := f.msg.EndMarket(f.ctx, &types.MsgEndMarket{Authority: settleAuth, Market: mkt})
		f.NoError(err)
	}
	f.restart()
	price = max(1, price*int64(70+r.Intn(61))/100)
	f.advanceWith(5, func() { f.quote(price) })
	// Some positions are closed at the final price now, and others are not.
	f.restart()
	for range len(people) {
		f.advance(5)
	}
	f.restart()
	now := f.market(mkt).Market
	f.Equal(types.Lifecycle_LIFECYCLE_SETTLED, now.Lifecycle)
	f.EqualValues(price, now.FinalPrice.Price)
	short := int64(0)
	for _, a := range people {
		m.cash[a.Addr] += m.lots[a.Addr] * price * tick
		m.lots[a.Addr] = 0
		if m.cash[a.Addr] < 0 {
			short, m.cash[a.Addr] = short-m.cash[a.Addr], 0
		}
	}
	m.deficit += short
	draw := min(m.deficit, m.insurance)
	m.insurance, m.deficit = m.insurance-draw, m.deficit-draw
	check(-1)
	claims, paid, left := now.Claims.Int64(), int64(0), m.insurance
	f.EqualValues(claims-m.deficit, now.Pool.Int64())
	r.Shuffle(len(people), func(i, j int) { people[i], people[j] = people[j], people[i] })
	for _, a := range people {
		if m.cash[a.Addr] == 0 {
			continue
		}
		p := f.position(a, mkt).Position
		want := p.Margin.Int64()
		if claim := p.Claim.Int64(); claim > 0 {
			part := new(big.Int).Mul(big.NewInt(claim), big.NewInt(claims-m.deficit))
			want += part.Div(part, big.NewInt(claims)).Int64()
			if want < m.cash[a.Addr] {
				seen["claim cut"]++
			}
			paid += want - p.Margin.Int64()
		}
		if want == 0 {
			continue
		}
		got, err := f.withdraw(a, mkt, 0)
		f.NoError(err)
		f.Equal(want, got)
		_, err = f.withdraw(a, mkt, 0)
		f.Error(err, "a claim is paid once")
	}
	left += claims - m.deficit - paid
	f.Less(claims-m.deficit-paid, int64(len(people)))
	f.sound()
	if f.market(mkt).Market.Claims.IsZero() && left > 0 {
		res, err := f.msg.WithdrawInsurance(f.ctx, &types.MsgWithdrawInsurance{Owner: owner, OperationId: f.op(), Market: mkt})
		f.NoError(err)
		f.Equal(left, res.Amount.Int64())
		f.Zero(f.market(mkt).Held.Int64())
	}
	f.sound()
}
