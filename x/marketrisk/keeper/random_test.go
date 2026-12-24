package keeper_test

import (
	"fmt"
	"math/rand"
	"os"
	"strconv"
	"testing"

	"cosmossdk.io/collections"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/stretchr/testify/require"

	queuetypes "github.com/terra-money/core/v2/x/liquidationqueue/types"
	"github.com/terra-money/core/v2/x/marketrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway/markettest"
)

// The model below repeats the market's arithmetic in plain numbers and one
// unit of collateral at a time. It shares no code with the module.

type account struct{ collateral, debt, credit int64 }

type book struct {
	who                                      []string
	at                                       map[string]*account
	cash, reserve, deficit, drawn, liqs, fee int64
	slots                                    []int64 // active funds of the bids
	price                                    int64
	// height is the block of sold, which is what it repaid of each position.
	height int64
	sold   map[string]int64
}

var discounts = []int64{0, 500, 1_000}

func up(a, b int64) int64 { return (a + b - 1) / b }

// sell fills slot by slot and returns the sold units and what they brought in.
func (b *book) sell(collateral, wanted int64) (sold, proceeds int64) {
	for i, d := range discounts {
		cost := func(q int64) int64 { return up(q*b.price*(10_000-d), 10_000) }
		q := int64(0)
		for q < collateral && cost(q) < wanted && cost(q+1) <= b.slots[i] {
			q++
		}
		b.slots[i] -= cost(q)
		sold, proceeds, collateral, wanted = sold+q, proceeds+cost(q), collateral-q, wanted-cost(q)
	}
	return sold, proceeds
}

// liquidate returns false when the module must refuse.
func (b *book) liquidate(who string, height int64) bool {
	if b.height != height {
		b.height, b.sold = height, map[string]int64{}
	}
	a := b.at[who]
	value := a.collateral * b.price
	if a.debt*10_000 <= value*7_500 {
		return false
	}
	full := a.debt*10_000 >= value*8_800
	target := up(a.debt*5_000, 10_000)
	if full || a.debt-target < 100 {
		target = a.debt
	}
	before := append([]int64(nil), b.slots...)
	sold, proceeds := b.sell(a.collateral, up(target*10_000, 10_000-150))
	fee, reserve := proceeds*100/10_000, proceeds*50/10_000
	net := proceeds - fee - reserve
	repaid := min(net, a.debt)
	left := a.collateral - sold
	last, again := b.sold[who]
	if sold == 0 || left > 0 && (repaid < min(target, 50) || again && repaid < target && repaid <= last) {
		b.slots = before
		return false
	}
	b.sold[who] += repaid
	b.fee, b.reserve, b.cash, b.liqs = b.fee+fee, b.reserve+reserve, b.cash+repaid, b.liqs+1
	a.collateral, a.debt, a.credit = left, a.debt-repaid, a.credit+net-repaid
	if left == 0 {
		draw := min(a.debt, b.reserve, 300)
		b.reserve, b.cash, b.drawn, b.deficit = b.reserve-draw, b.cash+draw, b.drawn+draw, b.deficit+a.debt-draw
		a.debt = 0
	}
	return true
}

func (f *fixture) compare(b *book, msg ...any) {
	f.t.Helper()
	m := f.market(mkt)
	var collateral, debt, credit int64
	for _, who := range b.who {
		a := b.at[who]
		require.Equal(f.t, []int64{a.collateral, a.debt, a.credit}, f.position(who, mkt), msg...)
		collateral, debt, credit = collateral+a.collateral, debt+a.debt, credit+a.credit
	}
	require.Equal(f.t, []int64{collateral, debt, credit, b.cash, b.reserve, b.deficit, b.drawn, b.liqs},
		[]int64{m.Collateral.Int64(), m.Debt.Int64(), m.Credits.Int64(), m.Cash.Int64(), m.Reserve.Int64(), m.DeficitTotal.Int64(), m.ReserveDrawn.Int64(), int64(m.LastLiquidation)}, msg...)
	require.Equal(f.t, b.fee, f.of(keep, usd), msg...)
	require.Equal(f.t, collateral, f.of(m.Custody, gold), msg...)
	require.Equal(f.t, b.cash+b.reserve+credit, f.of(m.Custody, usd), msg...)
	f.sound()
}

// slots reads what the bids can spend. A round that ends early takes its rest
// out of the market, which the model does not foresee.
func (f *fixture) slots() []int64 {
	out := make([]int64, len(discounts))
	for i := range out {
		round, err := f.q.Current.Get(f.ctx, collections.Join("acme/q1", uint32(i)))
		if err != nil {
			continue
		}
		r, err := f.q.Rounds.Get(f.ctx, collections.Join3("acme/q1", uint32(i), round))
		f.NoError(err)
		out[i] = r.Funds.Int64()
	}
	return out
}

func runs(standard int) int {
	if v, err := strconv.Atoi(os.Getenv("PLEDGE_LONG_RUNS")); err == nil && v > 0 {
		return v
	}
	return standard
}

// TestMarketAgainstExactModel runs one market and its queue through random
// prices, loans and liquidations and compares every number with the model.
func TestMarketAgainstExactModel(t *testing.T) {
	for seed := range runs(10) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { compareMarket(t, int64(seed), 700) })
	}
}

func compareMarket(t *testing.T, seed int64, steps int) {
	r := rand.New(rand.NewSource(seed))
	f := setup(t)
	b := &book{at: map[string]*account{}, cash: 1_000_000, slots: make([]int64, 3), price: 100}
	for i := range 12 {
		who := markettest.Account("user" + strconv.Itoa(i))
		b.who, b.at[who] = append(b.who, who), &account{}
		f.bank.Add(f.ctx, markettest.Addr(who), gold, n(100_000))
		f.bank.Add(f.ctx, markettest.Addr(who), usd, n(1_000_000))
	}
	gold0, usd0 := f.bank.Total(f.ctx, gold), f.bank.Total(f.ctx, usd)
	deficits, partials, refused := 0, 0, 0
	for step := range steps {
		who := b.who[r.Intn(len(b.who))]
		a := b.at[who]
		amount := 1 + r.Int63n(150)
		switch op := r.Intn(20); {
		case op < 3:
			require.NoError(t, f.deposit(who, mkt, amount), step)
			a.collateral += amount
		case op < 6:
			// The most that is allowed, or slightly more.
			loan := a.collateral*b.price*6_000/10_000 - a.debt + int64(r.Intn(2))
			open := f.market(mkt)
			ok := loan > 0 && loan <= b.cash && open.Deficit.IsZero() && open.Impaired.IsZero() && a.debt+loan >= 100 && (a.debt+loan)*10_000 <= a.collateral*b.price*6_000
			err := f.borrow(who, mkt, max(loan, 1))
			require.Equal(t, ok, err == nil, "step %d: %v", step, err)
			if ok {
				a.debt, b.cash = a.debt+loan, b.cash-loan
			}
		case op < 8:
			pay := min(amount*50, a.debt)
			if pay == 0 {
				continue
			}
			require.NoError(t, f.repay(who, mkt, pay), step)
			a.debt, b.cash = a.debt-pay, b.cash+pay
		case op < 9:
			take := min(amount, a.collateral)
			if take == 0 {
				continue
			}
			ok := a.debt*10_000 <= (a.collateral-take)*b.price*6_000
			require.Equal(t, ok, f.withdraw(who, mkt, take) == nil, step)
			if ok {
				a.collateral -= take
			}
		case op < 11:
			slot := r.Intn(3)
			f.bid("acme/q1", uint32(slot), 1+r.Int63n(20_000))
			f.advance(delay)
			b.slots = f.slots()
			f.quote(b.price)
		case op < 13:
			b.price = min(500, max(5, b.price*(60+r.Int63n(80))/100))
			if r.Intn(4) == 0 {
				b.price = 100
			}
			f.quote(b.price)
		case op < 17:
			// Mostly one that can be liquidated, if there is one.
			for i := range b.who {
				w := b.who[(step+i)%len(b.who)]
				if r.Intn(8) > 0 && b.at[w].debt*10_000 > b.at[w].collateral*b.price*7_500 {
					who, a = w, b.at[w]
					break
				}
			}
			before := *a
			ok := b.liquidate(who, f.ctx.BlockHeight())
			_, err := f.liquidate(who, mkt)
			require.Equal(t, ok, err == nil, "step %d: %v", step, err)
			if !ok {
				refused++
				continue
			}
			b.slots = f.slots()
			if l := f.last(mkt); l.Deficit.IsPositive() {
				deficits++
			}
			if a.debt > 0 && a.debt < before.debt {
				partials++
			}
		case op < 18:
			if a.credit == 0 {
				continue
			}
			_, err := f.msg.WithdrawCredit(f.ctx, &types.MsgWithdrawCredit{Signer: keep, Market: mkt, Borrower: who})
			require.NoError(t, err)
			a.credit = 0
		default:
			for _, w := range b.who {
				if *b.at[w] != (account{}) {
					f.mark(w, mkt)
				}
			}
			if m := f.market(mkt); m.Deficit.IsPositive() {
				_, err := f.msg.CoverDeficit(f.ctx, &types.MsgCoverDeficit{Payer: owner, OperationId: f.op(), Market: mkt, Amount: m.Deficit})
				require.NoError(t, err)
				b.cash += m.Deficit.Int64()
			}
		}
		if step%5 == 0 {
			f.compare(b, "step %d", step)
			require.Equal(t, gold0, f.bank.Total(f.ctx, gold))
			require.Equal(t, usd0, f.bank.Total(f.ctx, usd))
		}
		if step%100 == 99 {
			f.restart()
		}
	}
	f.compare(b)
	require.Positive(t, partials)
	t.Logf("%d liquidations, %d of them partial and %d with a deficit, %d refused; total deficit %d", b.liqs, partials, deficits, refused, b.deficit)
}

// TestCrash drops the price through hundreds of positions at once. Every
// block stays within its bounds, and at the end every loss is on record.
func TestCrash(t *testing.T) {
	const accounts, blockGas = 400, 10_000_000
	f := setup(t)
	r := rand.New(rand.NewSource(7))
	b := &book{at: map[string]*account{}, cash: 1_000_000, slots: make([]int64, 3), price: 100}
	for i := range accounts {
		who := markettest.Account("user" + strconv.Itoa(i))
		a := &account{collateral: 10 + r.Int63n(40)}
		a.debt = a.collateral * (30 + r.Int63n(31))
		f.bank.Add(f.ctx, markettest.Addr(who), gold, n(a.collateral))
		f.loan(who, mkt, a.collateral, a.debt)
		b.who, b.at[who], b.cash = append(b.who, who), a, b.cash-a.debt
	}
	for i := range 90 {
		f.bid("acme/q1", uint32(i%3), 4_000+r.Int63n(4_000))
	}
	// A block activates a bounded number of bids.
	f.advance(delay)
	for range 3 {
		f.advance(1)
	}
	b.slots = f.slots()
	gold0, usd0 := f.bank.Total(f.ctx, gold), f.bank.Total(f.ctx, usd)

	var first, last, most uint64
	least := uint64(blockGas)
	for block := 0; ; block++ {
		if block > 200 {
			t.Fatal("the crash is not resolved")
		}
		meter := storetypes.NewInfiniteGasMeter()
		ctx := f.ctx.WithGasMeter(meter)
		f.NoError(f.k.BeginBlocker(ctx))
		if block == 0 {
			first = meter.GasConsumed()
		}
		last = meter.GasConsumed()
		b.price = max(35, b.price-15)
		f.quote(b.price)
		done, over, spent := 0, 0, uint64(0)
		// Everybody tries every position, the worst way to fill a block.
		for _, who := range b.who {
			a := b.at[who]
			if a.debt*10_000 <= a.collateral*b.price*7_500 {
				continue
			}
			if spent+most > blockGas {
				over++
				continue
			}
			ok := b.liquidate(who, f.ctx.BlockHeight())
			gas := storetypes.NewInfiniteGasMeter()
			_, err := f.msg.Liquidate(f.ctx.WithGasMeter(gas), &types.MsgLiquidate{Liquidator: keep, OperationId: f.op(), Market: mkt, Borrower: who, MinRepay: n(0), MaxCollateral: n(0)})
			spent += gas.GasConsumed()
			if ok {
				least, most = min(least, gas.GasConsumed()), max(most, gas.GasConsumed())
			}
			require.Equal(t, ok, err == nil, "%s: %v", who, err)
			if ok {
				done++
				b.slots = f.slots()
			}
		}
		f.compare(b, "block %d", block)
		if done == 0 && over == 0 && b.price == 35 {
			break
		}
		if done == 0 {
			// The bids are used up. New ones come in.
			f.bid("acme/q1", 2, 100_000)
			f.advance(delay)
		}
		f.advance(1)
		b.slots = f.slots()
	}
	require.LessOrEqual(t, last, first+first/10, "the start of a block does not grow")
	require.Less(t, most, 2*least, "the work of a sale does not depend on how many there were")
	require.Positive(t, b.deficit)
	// Nobody owes anything that is not covered or on record.
	for _, who := range b.who {
		a := b.at[who]
		require.LessOrEqual(t, a.debt*10_000, a.collateral*b.price*7_500)
	}
	m := f.market(mkt)
	require.Equal(t, m.Supplied, m.Cash.Add(m.Debt).Add(m.Deficit))
	require.Equal(t, gold0, f.bank.Total(f.ctx, gold))
	require.Equal(t, usd0, f.bank.Total(f.ctx, usd))
	f.restart()

	// The bidders get everything they bought, once.
	_, q := f.state()
	for _, bid := range q.Bids {
		claim := &queuetypes.MsgClaimCollateral{Signer: keep, Queue: bid.Queue, Bid: bid.Id}
		_, _ = f.qmsg.ClaimCollateral(f.ctx, claim)
		again, err := f.qmsg.ClaimCollateral(f.ctx, claim)
		require.True(t, err != nil || again.Collateral.IsZero() && again.Returned.IsZero())
	}
	queue, err := f.q.GetQueue(f.ctx, "acme/q1")
	f.NoError(err)
	seized := queue.Received.Sub(queue.CollateralOwed())
	require.Equal(t, seized, f.bank.Of(f.ctx, bidder, gold))
	f.sound()
	t.Logf("%d to %d gas for a sale", least, most)
	t.Logf("%d liquidations of %d positions, deficit %d, reserve paid %d, dust %s", b.liqs, accounts, b.deficit, b.drawn, queue.CollateralOwed())
}

// TestNobodyDelaysALargeLiquidation searches for a borrower who gains from
// small loans, or from small sales of the large one, while the price falls. The
// same prices run twice from the same state: once the borrower acts first in
// every block, and once a keeper is alone.
func TestNobodyDelaysALargeLiquidation(t *testing.T) {
	worst := int64(0)
	for seed := range runs(12) {
		r := rand.New(rand.NewSource(int64(seed)))
		f := setup(t)
		c := config("acme/q1")
		c.CloseFactorBps = types.MinCloseFactorBps + uint32(r.Intn(9_001))
		pending, err := f.msg.ProposeConfig(f.ctx, &types.MsgProposeConfig{Owner: owner, Market: mkt, Config: c})
		f.NoError(err)
		_, err = f.msg.ApproveConfig(f.ctx, &types.MsgApproveConfig{RiskAuthority: riskAuth, Market: mkt, Commitment: pending.Commitment, EffectiveHeight: f.ctx.BlockHeight() + 10})
		f.NoError(err)
		f.blocks(10)
		large := 1_000 + r.Int63n(5_000)
		f.loan(alice, mkt, large, large*60)
		var small []string
		for i := range 100 + r.Intn(500) {
			who := markettest.Account("small" + strconv.Itoa(i))
			f.bank.Add(f.ctx, markettest.Addr(who), gold, n(2))
			f.loan(who, mkt, 2, 120)
			small = append(small, who)
		}
		f.bid("acme/q1", 0, 10_000_000)
		f.advance(delay)
		var prices []int64
		for price := int64(78 - r.Intn(10)); len(prices) < 6; price = price * (85 + r.Int63n(14)) / 100 {
			prices = append(prices, price)
		}
		perBlock, crumbs := 50+r.Intn(200), r.Intn(20)
		owes := func(who string, price int64) bool {
			p := f.position(who, mkt)
			return p[1]*10_000 > p[0]*price*7_500
		}
		// run returns what the lender and the reserve lose.
		run := func(attack bool) int64 {
			saved := f.ctx
			defer func() { f.ctx = saved }()
			f.ctx, _ = saved.CacheContext()
			left := small
			for _, price := range prices {
				f.advance(1)
				f.quote(price)
				if attack {
					for range min(perBlock, len(left)) {
						if owes(left[0], price) {
							_, err := f.liquidate(left[0], mkt)
							f.NoError(err)
						}
						left = left[1:]
					}
					for i := range crumbs {
						// Some are refused.
						_, _ = f.msg.Liquidate(f.ctx, &types.MsgLiquidate{Liquidator: alice, OperationId: f.op(), Market: mkt, Borrower: alice, MinRepay: n(0), MaxCollateral: n(large >> max(0, 12-i))})
					}
				}
				for owes(alice, price) {
					_, err := f.liquidate(alice, mkt)
					f.NoError(err, "seed %d: the large loan has to wait at %d", seed, price)
				}
				for _, who := range small {
					if owes(who, price) {
						_, err := f.liquidate(who, mkt)
						f.NoError(err)
					}
				}
			}
			f.sound()
			m := f.market(mkt)
			return m.DeficitTotal.Int64() + m.ReserveDrawn.Int64()
		}
		alone, attacked := run(false), run(true)
		worst = max(worst, attacked-alone)
		require.LessOrEqual(t, attacked, alone+int64(len(small)), "seed %d", seed)
	}
	t.Logf("the most that anyone could add to the lender's loss is %d units", worst)
}
