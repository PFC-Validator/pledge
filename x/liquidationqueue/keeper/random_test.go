package keeper_test

import (
	"fmt"
	"math/big"
	"math/rand"
	"os"
	"strconv"
	"testing"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/liquidationqueue/types"
)

// real is a number with so many digits that its own rounding never matters.
type real struct{ *big.Float }

func num(v int64) real           { return real{new(big.Float).SetPrec(600).SetInt64(v)} }
func (a real) plus(b real) real  { return real{new(big.Float).SetPrec(600).Add(a.Float, b.Float)} }
func (a real) times(b real) real { return real{new(big.Float).SetPrec(600).Mul(a.Float, b.Float)} }
func (a real) over(b real) real  { return real{new(big.Float).SetPrec(600).Quo(a.Float, b.Float)} }

// modelBid is a bid whose parts are never rounded.
type modelBid struct {
	id     uint64
	who    string
	slot   int
	wait   int64 // waiting funds
	due    int64
	round  *modelRound
	left   real // unspent
	earned real // collateral, in all of its rounds
	got    int64
	cuts   int64 // how often the bid's part was rounded for good
}

type modelRound struct {
	funds int64
	bids  []*modelBid
	over  bool
}

// share gives every bid of a round the same factor.
func (r *modelRound) scale(from, to real) {
	for _, b := range r.bids {
		b.left = b.left.times(to).over(from)
	}
}

func (r *modelRound) sum() real {
	s := num(0)
	for _, b := range r.bids {
		s = s.plus(b.left)
	}
	return s
}

type model struct {
	slots []*modelRound
	bids  map[uint64]*modelBid
	order []uint64
}

// leave takes whole units out for a bid. What rounding keeps from a bid that
// leaves for good belongs to the others.
func (m *model) leave(b *modelBid, amount int64, all bool) {
	r := b.round
	r.funds -= amount
	b.left = b.left.plus(num(-amount))
	b.cuts++
	if all {
		for i, o := range r.bids {
			if o == b {
				r.bids = append(r.bids[:i:i], r.bids[i+1:]...)
			}
		}
		b.left, b.round = num(0), nil
		if len(r.bids) == 0 {
			r.over = true
			return
		}
		if r.funds > 0 {
			r.scale(r.sum(), num(r.funds))
		}
	}
}

func ceilDiv(a, b int64) int64 { return (a + b - 1) / b }

// sell works out a sale one unit of collateral after the other.
func (m *model) sell(discounts []uint32, price, den, collateral, wanted int64, slots int) (sold, proceeds int64) {
	for i, d := range discounts {
		r := m.slots[i]
		if r == nil || r.over || slots == 0 {
			continue
		}
		at := func(q int64) int64 { return ceilDiv(q*price*int64(10_000-d), den*10_000) }
		q := int64(0)
		for q < collateral && at(q) < wanted && at(q+1) <= r.funds {
			q++
		}
		if q == 0 {
			if collateral > 0 && wanted > 0 {
				continue
			}
			break
		}
		cost := at(q)
		before := num(r.funds)
		for _, b := range r.bids {
			b.earned = b.earned.plus(num(q).times(b.left).over(before))
		}
		r.funds -= cost
		r.scale(before, num(r.funds))
		r.over = r.funds == 0
		sold, proceeds, collateral, wanted, slots = sold+q, proceeds+cost, collateral-q, wanted-cost, slots-1
	}
	return sold, proceeds
}

// runs lets a longer run be asked for with PLEDGE_LONG_RUNS.
func runs(standard int) int {
	if v, err := strconv.Atoi(os.Getenv("PLEDGE_LONG_RUNS")); err == nil && v > 0 {
		return v
	}
	return standard
}

// TestQueueAgainstExactModel compares long random runs with a model that never
// rounds a bidder's part and that sells one unit at a time.
func TestQueueAgainstExactModel(t *testing.T) {
	for seed := range runs(12) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { compare(t, int64(seed), 1_000) })
	}
}

func compare(t *testing.T, seed int64, steps int) {
	r := rand.New(rand.NewSource(seed))
	discounts := []uint32{0, 250, 1_000, 3_000}
	tr := terms(discounts...)
	tr.MinBid, tr.MaxSlotsPerFill = n(1+r.Int63n(20)), uint32(1+r.Intn(4))
	tr.LiquidatorFeeBps, tr.ReserveFeeBps = uint32(r.Intn(300)), uint32(r.Intn(300))
	f := setup(t, tr)
	minBid := tr.MinBid.Int64()
	people := []string{alice, bob, carol}
	m := &model{slots: make([]*modelRound, len(discounts)), bids: map[uint64]*modelBid{}}
	wealth := map[string]int64{}
	for _, p := range people {
		wealth[p] = f.of(p, usd)
	}
	gold0, usd0 := f.bank.Total(f.ctx, gold), f.bank.Total(f.ctx, usd)
	tiny := new(big.Float).SetFloat64(1e-9)
	below := func(a, b real) bool { return a.Cmp(new(big.Float).SetPrec(600).Add(b.Float, tiny)) <= 0 }

	activate := func() {
		// The model keeps the order in which the module activates.
		for {
			var next *modelBid
			for _, id := range m.order {
				b := m.bids[id]
				if b.wait > 0 && b.due <= f.ctx.BlockTime().Unix() && (next == nil || b.due < next.due) {
					next = b
				}
			}
			if next == nil {
				return
			}
			s := m.slots[next.slot]
			if s == nil || s.over {
				s = &modelRound{}
				m.slots[next.slot] = s
			}
			s.funds += next.wait
			next.left, next.round, next.wait = num(next.wait), s, 0
			next.cuts++
			s.bids = append(s.bids, next)
		}
	}
	any := func() *modelBid {
		if len(m.order) == 0 {
			return nil
		}
		return m.bids[m.order[max(0, len(m.order)-1-r.Intn(min(len(m.order), 25)))]]
	}
	sales, drained, early := 0, 0, 0
	for step := range steps {
		switch op := r.Intn(20); {
		case op < 6:
			slot, amount, who := r.Intn(len(discounts)), minBid+r.Int63n(pickInt(r, 10, 900, 9_000)), people[r.Intn(3)]
			res, err := f.msg.PlaceBid(f.ctx, &types.MsgPlaceBid{Bidder: who, OperationId: f.op(), Queue: queue, Slot: uint32(slot), Amount: sdk.NewInt64Coin(usd, amount)})
			if err != nil {
				require.True(t, wealth[who] < amount || openCount(m, who) >= 50, "step %d: %v", step, err)
				continue
			}
			wealth[who] -= amount
			m.bids[res.Bid] = &modelBid{id: res.Bid, who: who, slot: slot, wait: amount, due: res.ActiveUnixTime, left: num(0), earned: num(0)}
			m.order = append(m.order, res.Bid)
		case op < 9:
			f.advance(r.Int63n(delay))
			activate()
		case op < 14:
			price, den := 1+r.Int63n(300), pickInt(r, 1, 1, 7)
			collateral, target := 1+r.Int63n(400), 1+r.Int63n(20_000)
			req := request("s"+strconv.Itoa(step), price, collateral, target)
			req.PriceDen = n(den)
			gross := ceilDiv(target*10_000, 10_000-int64(tr.LiquidatorFeeBps+tr.ReserveFeeBps))
			live := map[*modelRound]bool{}
			for _, s := range m.slots {
				live[s] = s != nil && !s.over
			}
			sold, proceeds := m.sell(discounts, price, den, collateral, gross, int(tr.MaxSlotsPerFill))
			before := f.of(seller, usd) + f.of(keep, usd)
			fill, err := f.sell(req)
			if sold == 0 {
				require.Error(t, err, "step %d", step)
				continue
			}
			require.NoError(t, err, "step %d", step)
			require.Equal(t, []int64{sold, proceeds}, []int64{fill.Collateral.Int64(), fill.Proceeds.Int64()}, "step %d", step)
			require.Equal(t, before+proceeds, f.of(seller, usd)+f.of(keep, usd))
			sales++
			for slot, s := range m.slots {
				if !live[s] {
					continue
				}
				// The module also ends a round after so many near drains that
				// its shares cost too little. The bids then keep the rest.
				current, err := f.k.Current.Has(f.ctx, collections.Join(queue, uint32(slot)))
				require.NoError(t, err)
				if s.over {
					require.False(t, current)
					drained++
				} else if !current {
					s.over = true
					early++
				}
			}
		case op < 16:
			b := any()
			if b == nil {
				continue
			}
			unspent, _ := f.see(b.id)
			amount := int64(0)
			if r.Intn(2) == 0 && unspent > 0 {
				amount = r.Int63n(unspent + 1)
			}
			who := b.who
			res, err := f.msg.RetractBid(f.ctx, &types.MsgRetractBid{Bidder: who, OperationId: f.op(), Queue: queue, Bid: b.id, Amount: n(amount)})
			rest := unspent - amount
			if b.wait == 0 && b.round == nil || amount > 0 && rest > 0 && rest < minBid {
				require.Error(t, err, "step %d", step)
				continue
			}
			require.NoError(t, err, "step %d", step)
			got := res.Returned.Int64()
			wealth[who] += got
			if b.wait > 0 {
				b.wait -= got
			} else {
				m.leave(b, got, amount == 0 || amount == unspent)
			}
		case op < 17:
			b := any()
			if b == nil {
				continue
			}
			unspent, _ := f.see(b.id)
			slot := r.Intn(len(discounts))
			res, err := f.msg.RepriceBid(f.ctx, &types.MsgRepriceBid{Bidder: b.who, OperationId: f.op(), Queue: queue, Bid: b.id, Slot: uint32(slot)})
			if unspent < minBid {
				require.Error(t, err, "step %d", step)
				continue
			}
			require.NoError(t, err, "step %d", step)
			if b.round != nil {
				m.leave(b, unspent, true)
			}
			b.wait, b.slot, b.due = unspent, slot, res.ActiveUnixTime
		default:
			b := any()
			if b == nil {
				continue
			}
			_, claimable := f.see(b.id)
			collateral, returned, err := f.claim(b.id)
			if err != nil {
				require.Zero(t, claimable)
				continue
			}
			require.Equal(t, claimable, collateral)
			b.got += collateral
			wealth[b.who] += returned
			if b.round != nil && b.round.over {
				m.leave(b, returned, true)
			}
			again, back, _ := f.claim(b.id)
			require.Zero(t, again+back, "step %d: paid twice", step)
		}
		if step%50 == 49 {
			f.restart()
		}
		if step%10 != 9 {
			continue
		}

		// Every bid has what the model says, less what rounding may keep.
		require.NoError(t, f.k.CheckInvariant(f.ctx), "step %d", step)
		q, err := f.k.GetQueue(f.ctx, queue)
		require.NoError(t, err)
		waiting, active, residual := int64(0), int64(0), int64(0)
		ended := map[*modelRound]bool{}
		paid := map[string]int64{}
		for _, id := range m.order {
			b := m.bids[id]
			unspent, claimable := f.see(id)
			paid[b.who] += b.got
			total := num(b.got + claimable)
			require.True(t, below(total, b.earned), "step %d: bid %d earned %s and the model says %s", step, id, total, b.earned)
			require.True(t, below(b.earned, total.plus(num(1+b.cuts))), "step %d: bid %d earned %s and the model says %s", step, id, total, b.earned)
			if b.wait > 0 {
				waiting += b.wait
				require.Equal(t, b.wait, unspent)
				continue
			}
			if b.round != nil && b.round.over && !ended[b.round] {
				ended[b.round] = true
				residual += b.round.funds
			}
			require.True(t, below(num(unspent), b.left), "step %d: bid %d has %d and the model says %s", step, id, unspent, b.left)
			require.True(t, below(b.left, num(unspent+1)), "step %d: bid %d has %d and the model says %s", step, id, unspent, b.left)
		}
		for _, s := range m.slots {
			if s != nil && !s.over {
				active += s.funds
			}
		}
		require.Equal(t, []int64{waiting, active, residual}, []int64{q.Waiting.Int64(), q.Active.Int64(), q.Residual.Int64()}, "step %d", step)
		for _, p := range people {
			require.Equal(t, wealth[p], f.of(p, usd))
			require.Equal(t, paid[p], f.of(p, gold))
		}
		require.Equal(t, gold0, f.bank.Total(f.ctx, gold))
		require.Equal(t, usd0, f.bank.Total(f.ctx, usd))
	}
	require.Positive(t, sales)
	require.Positive(t, drained)

	// Everyone leaves. Only rounding dust stays.
	for _, id := range m.order {
		b := m.bids[id]
		_, _ = f.msg.RetractBid(f.ctx, &types.MsgRetractBid{Bidder: b.who, OperationId: f.op(), Queue: queue, Bid: id, Amount: n(0)})
		_, _, _ = f.claim(id)
	}
	q, err := f.k.GetQueue(f.ctx, queue)
	require.NoError(t, err)
	require.True(t, q.Waiting.IsZero() && q.Active.IsZero() && q.Residual.IsZero() && q.Collateral.IsZero())
	require.Equal(t, q.SettlementDust, f.bank.Of(f.ctx, q.Custody, usd))
	require.Equal(t, q.CollateralDust, f.bank.Of(f.ctx, q.Custody, gold))
	t.Logf("%d sales, %d drained and %d early ended rounds, %d bids, dust %s%s and %s%s", sales, drained, early, len(m.order), q.SettlementDust, usd, q.CollateralDust, gold)
	require.NoError(t, f.k.CheckInvariant(f.ctx))
}

func openCount(m *model, who string) (open int) {
	for _, b := range m.bids {
		if b.who == who && (b.wait > 0 || b.round != nil || b.earned.Sign() > 0) {
			open++
		}
	}
	return open
}

func pickInt(r *rand.Rand, from ...int64) int64 { return from[r.Intn(len(from))] }
