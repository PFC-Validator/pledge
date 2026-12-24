package pledgeway_test

import (
	"math/rand/v2"
	"testing"
	"time"

	"cosmossdk.io/collections"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/pledgeway"
	vaults "github.com/terra-money/core/v2/x/vaults/types"
)

// dFund follows what every holder of one vault is worth at the true price of
// gold, whether or not the chain knows that price.
type dFund struct {
	*dWorld
	names []string
	gold  int64
	open  map[string][]uint64
}

func newFund(t testing.TB, names ...string) *dFund {
	f := &dFund{dWorld: dNew(t), names: names, gold: 100, open: map[string][]uint64{}}
	f.pool("acme/fund", func(t *vaults.Terms) { t.MaxDailyTrade = vaults.MaxAmount })
	return f
}

// known makes the true price known. Without it the chain's price gets old.
func (f *dFund) known() { f.quote(dGold, f.gold*1_000) }

// silence goes on for longer than a price may be old.
func (f *dFund) silence() {
	f.SkipTime(2 * time.Minute)
	f.NextBlock(1)
}

func (f *dFund) request(name string, id uint64) { f.open[name] = append(f.open[name], id) }

func (f *dFund) redeem(name string, shares sdkmath.Int) error {
	var res vaults.MsgRedeemResponse
	err := f.send(&vaults.MsgRedeem{Owner: f.who(name), OperationId: f.op(), Pool: "acme/fund", Shares: shares, MinAmount: dn(0)}, &res)
	if err == nil {
		f.request(name, res.Request)
	}
	return err
}

func (f *dFund) put(name string, amount int64) error {
	var res vaults.MsgDepositResponse
	err := f.send(&vaults.MsgDeposit{Owner: f.who(name), OperationId: f.op(), Pool: "acme/fund", Amount: dusd(amount), MinShares: dn(0)}, &res)
	if err == nil {
		f.request(name, res.Request)
	}
	return err
}

func (f *dFund) cancel(name string, id uint64) error {
	return f.send(&vaults.MsgCancelRequest{Owner: f.who(name), Pool: "acme/fund", Request: id}, nil)
}

func (f *dFund) inKind(name string, shares sdkmath.Int) error {
	return f.send(&vaults.MsgRedeemInKind{Owner: f.who(name), OperationId: f.op(), Pool: "acme/fund", Shares: shares}, nil)
}

func (f *dFund) buy(gold int64) error {
	n := max(gold, -gold)
	pay, receive := dusd(n*f.gold), sdk.NewInt64Coin(dGold, n)
	if gold < 0 {
		pay, receive = receive, pay
	}
	return f.send(&vaults.MsgTrade{Manager: f.who("owner"), Counterparty: f.who("lender"), OperationId: f.op(), Pool: "acme/fund", Pay: pay, Receive: receive}, nil)
}

// free is what a holder has not put in the queue.
func (f *dFund) free(name string) sdkmath.Int {
	s, err := f.App.Keepers.VaultsKeeper.Shares.Get(f.Ctx, collections.Join("acme/fund", f.who(name)))
	if err != nil {
		return dn(0)
	}
	return s.Amount.Sub(s.Locked)
}

// worth is everything a holder has at the true price.
func (f *dFund) worth(name string) int64 {
	p := f.fundState("acme/fund")
	v := f.has(f.who(name), Denom) + f.has(f.who(name), dGold)*f.gold
	if p.TotalShares.IsPositive() {
		total := p.Cash.Add(p.Holdings[0].Amount.MulRaw(f.gold)).Add(p.Principal).Add(p.Interest)
		v += f.shares(name, "acme/fund").Mul(total).Quo(p.TotalShares).Int64()
	}
	for _, id := range f.open[name] {
		r, err := f.App.Keepers.VaultsKeeper.Requests.Get(f.Ctx, collections.Join("acme/fund", id))
		if err != nil {
			continue
		}
		v += r.Payable.Int64()
		if r.IsPending() && r.Kind == vaults.RequestKind_REQUEST_KIND_DEPOSIT {
			v += r.Remaining.Int64()
		}
	}
	return v
}

func (f *dFund) worths() map[string]int64 {
	all := map[string]int64{}
	for _, name := range f.names {
		all[name] = f.worth(name)
	}
	return all
}

// leave takes everything out in one way or another, without a price.
func (f *dFund) leave(name string) {
	f.t.Helper()
	for _, id := range f.open[name] {
		r, err := f.App.Keepers.VaultsKeeper.Requests.Get(f.Ctx, collections.Join("acme/fund", id))
		if err == nil && r.IsPending() {
			require.NoError(f.t, f.cancel(name, id), "%s cannot take back request %d", name, id)
		}
	}
	if s := f.free(name); s.IsPositive() {
		require.NoError(f.t, f.inKind(name, s), "%s is trapped", name)
	}
	require.True(f.t, f.shares(name, "acme/fund").IsZero())
}

// aside runs something on a copy of the state.
func (f *dFund) aside(do func()) {
	saved, open := f.Ctx, map[string][]uint64{}
	for name, ids := range f.open {
		open[name] = append([]uint64{}, ids...)
	}
	ctx, _ := saved.CacheContext()
	f.setCtx(ctx)
	do()
	f.setCtx(saved)
	f.open = open
}

func orders(names []string) [][]string {
	if len(names) == 0 {
		return [][]string{nil}
	}
	var all [][]string
	for i, first := range names {
		rest := append(append([]string{}, names[:i]...), names[i+1:]...)
		for _, o := range orders(rest) {
			all = append(all, append([]string{first}, o...))
		}
	}
	return all
}

// Alice waits with an exit that is due, bob with one that is not, carol only
// holds and dave has just paid in. Prices stop and the true one moves. Whoever
// goes first, everyone gets out with their part.
func TestDOutageExitsInEveryOrder(t *testing.T) {
	for _, moved := range []int64{100, 60, 170} {
		f := newFund(t, "alice", "bob", "carol", "dave")
		for name, amount := range map[string]int64{"alice": 4_000_000, "bob": 3_000_000, "carol": 2_000_000} {
			require.NoError(t, f.put(name, amount))
		}
		f.next(1)
		require.NoError(t, f.buy(75_000))
		f.next(1)
		// The cash pays a part of alice's exit and the rest waits.
		require.NoError(t, f.redeem("alice", f.free("alice")))
		f.next(6)
		require.True(t, f.fundState("acme/fund").Cash.IsZero())
		// Bob asks to leave when there is already no price, and dave pays in.
		f.silence()
		require.NoError(t, f.redeem("bob", f.free("bob")))
		require.NoError(t, f.put("dave", 5_000_000))
		require.True(t, f.shares("alice", "acme/fund").IsPositive())
		f.gold = moved
		for _, wait := range []bool{false, true} {
			if wait {
				f.silence()
				f.silence()
			}
			before := f.worths()
			for _, order := range orders(f.names) {
				f.aside(func() {
					for _, name := range order {
						f.leave(name)
						for who, v := range f.worths() {
							require.InDelta(t, before[who], v, float64(2*moved), "%s after %s left in the order %v", who, name, order)
						}
						f.sound()
					}
					p := f.fundState("acme/fund")
					require.True(t, p.TotalShares.IsZero() && p.PendingDeposits.IsZero() && p.Payable.IsZero())
					require.LessOrEqual(t, p.Holdings[0].Amount.Int64()+p.Cash.Int64(), int64(4), "something stays behind")
				})
			}
			// Those who do not leave in kind lose nothing by the others' doing so.
			for _, order := range orders([]string{"bob", "carol"}) {
				f.aside(func() {
					for _, name := range order {
						f.leave(name)
					}
					for range 8 {
						f.NextBlock(1)
						f.known()
					}
					_ = f.buy(-f.fundState("acme/fund").Holdings[0].Amount.Int64())
					for range 3 {
						f.NextBlock(1)
						f.known()
					}
					for who, v := range f.worths() {
						require.InDelta(t, before[who], v, float64(4*moved), "%s after the price came back", who)
					}
					require.True(t, f.shares("alice", "acme/fund").IsZero(), "alice's exit was paid at last")
					require.True(t, f.shares("dave", "acme/fund").IsPositive())
					f.sound()
				})
			}
		}
	}
}

// Many tiny exits in front of everybody else's keep nobody in, with a price
// or without one, and neither does somebody who cannot be paid.
func TestDTinyExitsTrapNobody(t *testing.T) {
	f := newFund(t, "alice", "bob")
	require.NoError(t, f.put("alice", 1_000_000))
	require.NoError(t, f.put("bob", 1_000_000))
	params, err := f.App.Keepers.VaultsKeeper.Params.Get(f.Ctx)
	require.NoError(t, err)
	var sybils []string
	for i := range 13 {
		sybils = append(sybils, "sybil"+string(rune('a'+i)))
		f.fund(sybils[i], dusd(10_000))
		require.NoError(t, f.put(sybils[i], 10_000))
	}
	f.next(1)
	require.NoError(t, f.buy(19_000))
	f.next(1)
	n := 0
	for _, name := range sybils {
		for range params.MaxOpenRequests {
			require.NoError(t, f.redeem(name, f.shares(name, "acme/fund").QuoRaw(100)))
			n++
		}
	}
	require.Greater(t, n, 2*int(params.MaxBlockSettlements)-1)
	require.NoError(t, f.redeem("alice", f.free("alice")))
	f.SkipTime(20 * time.Second)
	before := f.worths()
	for _, priced := range []bool{true, false} {
		f.aside(func() {
			if priced {
				f.known()
			} else {
				f.silence()
			}
			require.NoError(t, f.inKind("bob", f.free("bob")))
			if !priced {
				f.leave("alice")
			}
			for _, name := range f.names {
				require.InDelta(t, before[name], f.worth(name), 500, name)
			}
			f.sound()
		})
	}
}

// A borrower cannot use a small loan to keep holders from their way out in
// kind when prices are gone, once somebody has asked to leave.
func TestDALoanCannotTrapHolders(t *testing.T) {
	f := newFund(t, "alice", "bob")
	require.NoError(t, f.put("alice", 1_000_000))
	require.NoError(t, f.put("bob", 1_000_000))
	f.next(1)
	require.NoError(t, f.buy(10_000))
	f.do(&vaults.MsgSetLine{Manager: f.who("owner"), Pool: "acme/fund", Borrower: f.who("eve"), Ceiling: dn(1_000), RepayByUnixTime: f.Unix() + 100_000}, nil)
	f.next(4)
	draw := func() error {
		return f.send(&vaults.MsgDraw{Borrower: f.who("eve"), OperationId: f.op(), Pool: "acme/fund", Amount: dn(1)}, nil)
	}
	repay := func() {
		for owes := true; owes; {
			var res vaults.MsgRepayResponse
			f.do(&vaults.MsgRepay{Payer: f.who("alice"), OperationId: f.op(), Pool: "acme/fund", Borrower: f.who("eve"), Amount: dn(1)}, &res)
			owes = res.Owed.IsPositive()
		}
	}
	require.NoError(t, draw())
	f.silence()
	require.ErrorIs(t, f.inKind("alice", f.free("alice")), pledgeway.ErrState)
	require.NoError(t, f.redeem("bob", f.free("bob")))
	f.silence()
	repay()
	require.ErrorIs(t, draw(), pledgeway.ErrState, "an exit is due first")
	require.NoError(t, f.inKind("alice", f.free("alice")))
	f.leave("bob")
	f.sound()
}

// At the true price no step of anybody moves worth from one holder to another,
// in any order and with prices coming and going. At any time everyone can go.
func TestDFundRandomRuns(t *testing.T) {
	did := map[string]int{}
	for i := range int64(*dRuns) {
		seed := *dSeed + i
		f := newFund(t, "alice", "bob", "carol", "dave")
		r := rand.New(rand.NewPCG(uint64(seed), 7))
		known := true
		for step := range *dSteps {
			name := f.names[r.IntN(len(f.names))]
			before := f.worths()
			slack := float64(3 * f.gold)
			var err error
			what := ""
			switch n := r.IntN(100); {
			case n < 16:
				what, err = "deposit", f.put(name, 1+r.Int64N(3_000_000))
			case n < 36:
				if s := f.free(name); s.IsPositive() {
					part := s
					if r.IntN(2) == 0 {
						part = sdkmath.MaxInt(sdkmath.OneInt(), s.MulRaw(1+r.Int64N(99)).QuoRaw(100))
					}
					what, err = "redeem", f.redeem(name, part)
				}
			case n < 48:
				if s := f.free(name); s.IsPositive() {
					part := sdkmath.MaxInt(sdkmath.OneInt(), s.MulRaw(1+r.Int64N(100)).QuoRaw(100))
					what, err = "in kind", f.inKind(name, part)
				}
			case n < 56:
				if ids := f.open[name]; len(ids) > 0 {
					what, err = "cancel", f.cancel(name, ids[r.IntN(len(ids))])
				}
			case n < 72:
				p := f.fundState("acme/fund")
				if gold := p.Holdings[0].Amount.Int64(); r.IntN(2) == 0 && gold > 0 {
					what, err = "sell", f.buy(-1-r.Int64N(gold))
				} else if cash := p.Cash.Int64() / f.gold; cash > 0 {
					what, err = "buy", f.buy(1+r.Int64N(cash))
				}
			case n < 75:
				known = !known
				if known {
					f.known()
				} else {
					f.silence()
				}
				slack *= 4
			case n < 80:
				// Holders carry this together. The chain learns it at once or
				// when prices are back.
				f.gold = max(20, f.gold*(80+r.Int64N(45))/100)
				if known {
					f.known()
				}
				continue
			default:
				f.NextBlock(1)
				if known {
					f.known()
				}
				what, slack = "block", slack*4
			}
			if what != "" && err == nil {
				did[what]++
			}
			for who, v := range f.worths() {
				require.InDelta(t, before[who], v, slack, "seed %d, step %d: %s by %s moved the worth of %s", seed, step, what, name, who)
			}
			if step%25 == 0 {
				f.sound()
				f.aside(func() {
					f.silence()
					before := f.worths()
					for _, i := range r.Perm(len(f.names)) {
						f.leave(f.names[i])
					}
					for who, v := range f.worths() {
						require.InDelta(t, before[who], v, float64(3*f.gold), "seed %d, step %d: %s after everyone left", seed, step, who)
					}
					f.sound()
				})
			}
			if step == *dSteps/2 {
				if known {
					f.reborn()
				}
			}
		}
	}
	t.Logf("%v", did)
	for _, what := range []string{"deposit", "redeem", "in kind", "cancel", "buy", "sell"} {
		require.Positive(t, did[what], what)
	}
}
