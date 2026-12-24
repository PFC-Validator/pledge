package pledgeway_test

import (
	"fmt"
	"maps"
	"math/rand"
	"slices"
	"testing"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/stretchr/testify/require"

	collateral "github.com/terra-money/core/v2/x/collateral/types"
	spot "github.com/terra-money/core/v2/x/marketexecution/types"
	privacy "github.com/terra-money/core/v2/x/marketprivacy/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	policy "github.com/terra-money/core/v2/x/policy/types"
)

var dTraders = []string{"alice", "bob", "carol", "eve"}

// dPaid is a round whose orders pay in advance, in small steps. It knows what
// everybody had before.
type dPaid struct {
	*dDark
	orders  []dSecret
	round   uint64
	before  map[string]int64
	gift    int64
	undo    map[string]func()
	changed bool
}

func newPaid(t testing.TB, seed int64) *dPaid {
	w := &dPaid{dDark: newDark(t, dTraders...), before: map[string]int64{}, undo: map[string]func(){}}
	rng := rand.New(rand.NewSource(seed))
	k := w.App.Keepers
	p, err := k.MarketExecutionKeeper.Params.Get(w.Ctx)
	require.NoError(t, err)
	p.MaxBatchOrders = 2
	require.NoError(t, k.MarketExecutionKeeper.Params.Set(w.Ctx, p))
	q, err := k.MarketPrivacyKeeper.Params.Get(w.Ctx)
	require.NoError(t, err)
	q.MaxStep = 3
	require.NoError(t, k.MarketPrivacyKeeper.Params.Set(w.Ctx, q))
	for _, name := range append([]string{"heir"}, dTraders...) {
		for _, d := range []string{Denom, dGold} {
			w.before[name+d] = w.owns(name, d)
		}
	}
	w.until(privacy.Phase_PHASE_COMMIT)
	// Many cross, some in part, some want a minimum, and one pays to somebody
	// else.
	for i := range 12 {
		side, price := dBuy, uint64(8+rng.Intn(8))
		if i%2 == 1 {
			side, price = dSell, uint64(4+rng.Intn(8))
		}
		lots := uint64(5 + rng.Intn(60))
		w.orders = append(w.orders, w.commit(w.secret(dTraders[rng.Intn(4)], side, lots, price, func(o *spot.OrderPayload) {
			if rng.Intn(4) == 0 {
				o.MinLots = lots
			}
			if rng.Intn(3) == 0 {
				o.Beneficiary = w.who("heir")
			}
		})))
	}
	w.round = w.orders[0].round
	w.until(privacy.Phase_PHASE_REVEAL)
	for _, s := range w.orders {
		require.NoError(t, w.open(s))
	}
	w.until(privacy.Phase_PHASE_SETTLE)
	return w
}

// owns is what a person has on the account and in the vault.
func (w *dPaid) owns(name, denom string) int64 {
	l, err := w.App.Keepers.CollateralKeeper.Ledgers.Get(w.Ctx, collections.Join(name+"/vault", denom))
	if err != nil {
		return w.has(w.who(name), denom)
	}
	return w.has(w.who(name), denom) + l.Credited.Int64()
}

// fork runs f on a copy of the round.
func (w *dPaid) fork(f func(w *dPaid)) {
	ctx, _ := w.Ctx.CacheContext()
	c := *w
	c.dDark = &dDark{&dWorld{Chain: w.On(w.t), ops: w.ops, price: maps.Clone(w.price), throughput: w.throughput}}
	c.setCtx(ctx)
	c.undo = map[string]func(){}
	f(&c)
}

func (w *dPaid) cancel(who string, s dSecret) error {
	id := w.order(s).Id
	if id == "" {
		return nil
	}
	return w.send(&spot.MsgCancelOrder{Principal: w.who(who), OrderId: id}, nil)
}

// trouble is all that can go wrong in the middle of a round.
func (w *dPaid) trouble() map[string]func() {
	pause := func(on bool) { w.do(&spot.MsgPauseMarket{Owner: w.who("owner"), Market: dSealed, Paused: on}, nil) }
	// With batches as small as here, governance could not turn it on again.
	active := func(on bool) {
		_ = w.send(&privacy.MsgSetVenueActive{Authority: w.Gov(), Market: dSealed, Active: on}, nil)
	}
	all := map[string]func(){
		"the market is paused": func() { pause(true); w.undo["pause"] = func() { pause(false) } },
		"the venue is closed":  func() { active(false); w.undo["venue"] = func() { active(true) } },
		"the fee changes": func() {
			if !w.changed {
				w.changed = true
				w.setFee(25)
			}
		},
		"somebody sends coins": func() {
			if w.send(&banktypes.MsgSend{FromAddress: w.who("dave"), ToAddress: spot.ClearingAddress().String(), Amount: sdk.NewCoins(dusd(5), sdk.NewInt64Coin(dGold, 5))}, nil) == nil {
				w.gift += 5
			}
		},
		"the chain restarts": func() { w.reborn() },
		"everybody cancels": func() {
			for _, s := range w.orders {
				_ = w.cancel(s.name, s)
			}
		},
		"nobody works": func() { w.next(3) },
	}
	for _, d := range []string{Denom, dGold} {
		all[d+" cannot be sent"] = func() { w.FreezeSends(d, true); w.undo[d] = func() { w.FreezeSends(d, false) } }
	}
	for _, name := range []string{"alice", "heir", "bob"} {
		all[name+" cannot receive"] = func() {
			if w.undo[name] == nil {
				w.undo[name] = w.FailTransfers(newActor("d " + name))
			}
		}
	}
	for _, name := range []string{"alice", "carol"} {
		all[name+" refuses to pay"] = func() {
			me := w.who(name)
			_ = w.send(&policy.MsgSetRules{Signer: me, Rules: policy.Rules{Scope: name + "/vault", Admin: me, Reason: "test",
				Budgets: []policy.Budget{{Denom: Denom, Capacity: dn(1), RefillPerBlock: dn(1)}, {Denom: dGold, Capacity: dn(1), RefillPerBlock: dn(1)}}}}, nil)
		}
	}
	return all
}

func (w *dPaid) repair() {
	for _, name := range slices.Sorted(maps.Keys(w.undo)) {
		w.undo[name]()
		delete(w.undo, name)
	}
}

// step lets the keeper do one step, and checks what holds at any time: only
// the principal can cancel, and nobody gets money back that still counts.
func (w *dPaid) step() bool {
	w.t.Helper()
	worked := w.advance("keeper", w.round, 0) == nil
	for _, s := range w.orders {
		o := w.order(s)
		if o.Id == "" {
			continue
		}
		require.Error(w.t, w.cancel("dave", s))
		if o.Collected && o.IsOpen() && w.now().Phase == privacy.Phase_PHASE_SETTLE && w.now().Round == w.round {
			require.Error(w.t, w.cancel(s.name, s), "it has paid and counts")
		}
	}
	// Anybody may clear out orders that cannot trade any more, and nothing else.
	res, err := w.settleSpot(dSealed)
	require.True(w.t, err != nil || res.Batch.Lots == 0, "somebody trades past the round")
	message, broken := w.App.Keepers.MarketExecutionKeeper.Invariant(w.Ctx)
	require.False(w.t, broken, message)
	return worked
}

// over goes on to the end of the round. Then all troubles end.
func (w *dPaid) over() {
	for w.Height() < w.orders[0].order.Doc.Deadline.Height {
		w.next(1)
	}
	w.repair()
}

// returned requires that everybody has all of their money, but for what their
// orders traded. When keepers is false, only the principals act.
func (w *dPaid) returned(keepers bool) (traded, stuck int) {
	w.t.Helper()
	for keepers && w.advance("keeper", w.round, 0) == nil {
	}
	due := map[string]int64{}
	for name, had := range w.before {
		due[name] = had
	}
	for _, s := range w.orders {
		o := w.order(s)
		if o.Id != "" && (o.IsOpen() || o.State == spot.OrderState_ORDER_STATE_SUSPENDED || o.Collected && !(o.Held.IsZero() && o.Owed.IsZero())) {
			stuck++
			require.NoError(w.t, w.cancel(s.name, s), "%s cannot get the money of an order that is %s and holds %s and is owed %s", s.name, o.State, o.Held, o.Owed)
			require.Error(w.t, w.cancel(s.name, s), "a second time")
		}
		if o = w.order(s); o.Id != "" {
			require.False(w.t, o.IsOpen())
			require.True(w.t, !o.Collected || o.Held.IsZero() && o.Owed.IsZero(), "%s: %s held and %s owed", s.name, o.Held, o.Owed)
			gives, gets := Denom, dGold
			if o.Terms.Side == dSell {
				gives, gets = dGold, Denom
			}
			to := s.name
			if o.Terms.Beneficiary == w.who("heir") {
				to = "heir"
			}
			due[s.name+gives] -= o.Debited().Int64()
			due[to+gets] += o.Received.Int64()
			traded += int(o.Filled)
		}
		terms, err := spot.DecodeOrder(s.order.Doc)
		require.NoError(w.t, err)
		r, err := w.App.Keepers.CollateralKeeper.Reservations.Get(w.Ctx, terms.Reservation)
		require.NoError(w.t, err)
		if r.State == collateral.ReservationState_RESERVATION_STATE_ACTIVE {
			require.NoError(w.t, w.send(&collateral.MsgRelease{Owner: w.who(s.name), Reservation: r.Id}, nil), "%s's funds are locked", s.name)
		}
	}
	for _, name := range append([]string{"heir"}, dTraders...) {
		for _, d := range []string{Denom, dGold} {
			require.Equal(w.t, due[name+d], w.owns(name, d), "%s's %s", name, d)
			if l, err := w.App.Keepers.CollateralKeeper.Ledgers.Get(w.Ctx, collections.Join(name+"/vault", d)); err == nil {
				require.True(w.t, l.Reserved.IsZero(), "%s has %s locked", name, d)
			}
		}
	}
	for _, d := range []string{Denom, dGold} {
		require.Equal(w.t, w.gift, w.has(spot.ClearingAddress().String(), d), "the clearing account keeps %s", d)
	}
	w.sound()
	return traded, stuck
}

// Each trouble starts after each step of a round and lasts until it is over,
// or only for a while. Whether keepers finish the work or everybody asks alone,
// all get back what did not trade.
func TestDPaidOrdersGetTheirMoneyBack(t *testing.T) {
	w := newPaid(t, *dSeed)
	names := slices.Sorted(maps.Keys(w.trouble()))
	steps := 0
	w.fork(func(w *dPaid) {
		for blocks := 0; blocks < 2; {
			if w.step() {
				steps, blocks = steps+1, 0
				continue
			}
			w.next(1)
			blocks++
		}
		w.over()
		traded, _ := w.returned(true)
		t.Logf("%d steps without trouble, %d lots bought and sold", steps, traded)
		require.Positive(t, traded)
	})
	for _, name := range names {
		most, claims := 0, 0
		for at := range steps + 1 {
			for _, lasting := range []bool{true, false} {
				w.fork(func(w *dPaid) {
					done := 0
					for idle := 0; idle < 3; {
						if done == at && idle == 0 {
							w.trouble()[name]()
							done++
						}
						if w.step() {
							done, idle = done+1, 0
							continue
						}
						w.next(1)
						if idle++; !lasting {
							w.repair()
						}
					}
					w.over()
					traded, stuck := w.returned(at%2 == 0)
					most, claims = max(most, traded), claims+stuck
				})
			}
		}
		t.Logf("%s: up to %d lots traded, %d claims by hand", name, most, claims)
	}
}

// The same with troubles at random, several at a time.
func TestDPaidOrdersInRandomTrouble(t *testing.T) {
	for run := range *dRuns {
		seed := *dSeed + int64(run)
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			w := newPaid(t, seed)
			rng := rand.New(rand.NewSource(seed))
			names := slices.Sorted(maps.Keys(w.trouble()))
			for range 12 {
				w.fork(func(w *dPaid) {
					var log []string
					defer func() {
						if t.Failed() {
							t.Log(log)
						}
					}()
					for w.Height() < w.orders[0].order.Doc.Deadline.Height {
						switch rng.Intn(8) {
						case 0:
							name := names[rng.Intn(len(names))]
							log = append(log, name)
							w.trouble()[name]()
						case 1:
							log = append(log, "repair")
							w.repair()
						case 2, 3:
							w.next(1)
						default:
							log = append(log, fmt.Sprint(w.step()))
						}
					}
					w.repair()
					w.returned(rng.Intn(2) == 0)
				})
			}
		})
	}
}

// A person whose payment fails late, or whose account is closed for a while,
// changes nothing for those who come after: the next round trades in full.
func TestDTheNextRoundDoesNotWait(t *testing.T) {
	w := newDark(t, "alice", "bob", "carol")
	w.until(privacy.Phase_PHASE_COMMIT)
	stuck := w.commit(w.secret("carol", dBuy, 100, 9))
	other := w.commit(w.secret("bob", dSell, 40, 2))
	w.until(privacy.Phase_PHASE_REVEAL)
	require.NoError(t, w.open(stuck))
	require.NoError(t, w.open(other))
	w.until(privacy.Phase_PHASE_SETTLE)
	require.NoError(t, w.advance("keeper", stuck.round, 0))
	w.next(1)
	restore := w.FailTransfers(newActor("d carol"))
	require.NoError(t, w.advance("keeper", stuck.round, 0))
	o := w.order(stuck)
	require.EqualValues(t, 40, o.Filled)
	require.True(t, o.Owed.IsPositive() && o.Held.IsPositive())
	w.until(privacy.Phase_PHASE_COMMIT)
	for w.advance("keeper", stuck.round, 0) == nil {
	}
	w.reborn()
	alice, bob := w.commit(w.secret("alice", dBuy, 100, 3)), w.commit(w.secret("bob", dSell, 100, 2))
	w.until(privacy.Phase_PHASE_REVEAL)
	require.NoError(t, w.open(alice))
	require.NoError(t, w.open(bob))
	w.finish(alice.round, 0)
	require.EqualValues(t, 100, w.order(alice).Filled)
	require.EqualValues(t, 100, w.order(bob).Filled)
	restore()
	w.do(&spot.MsgCancelOrder{Principal: w.who("carol"), OrderId: o.Id}, nil)
	o = w.order(stuck)
	require.True(t, o.Owed.IsZero() && o.Held.IsZero())
	w.sound()
}

// costly makes each payment of a vault use more gas, by rules that name so many
// actions for somebody who never does any. The owner needs no grant, so
// nothing else changes.
func (w *dDark) costly(name string, actions int) {
	w.t.Helper()
	me := w.who(name)
	rules := policy.Rules{Scope: name + "/vault", Admin: me, Reason: "test"}
	for i := range actions {
		if i%64 == 0 {
			rules.Grants = append(rules.Grants, policy.Grant{Principal: w.who("friend"), MaxAmount: dn(1)})
		}
		g := &rules.Grants[len(rules.Grants)-1]
		g.Actions = append(g.Actions, fmt.Sprintf("%064d", i))
	}
	w.do(&policy.MsgSetRules{Signer: me, Rules: rules}, nil)
}

// Eve makes each payment as dear as it may be, or a little dearer, so that it
// fails after using all of its gas. A round full of such orders has to finish
// in the shortest settle phase that is accepted. A block has room for the gas
// of its reveals, with 10 for each byte and 1,000 for a signature, as a
// transaction pays.
func TestDDearPaymentsCannotStallARound(t *testing.T) {
	for _, actions := range []int{0, 250, 300, 350, 4_000} {
		t.Run(fmt.Sprintf("%d actions", actions), func(t *testing.T) {
			w := darkMarket(t, "alice", "bob", "eve")
			require.NoError(t, w.venue(20))
			w.until(privacy.Phase_PHASE_COMMIT)
			alice, bob := w.commit(w.secret("alice", dBuy, 100, 3)), w.commit(w.secret("bob", dSell, 100, 2))
			all := []dSecret{alice, bob}
			for range 150 {
				all = append(all, w.commit(w.secret("eve", dBuy, 1, 4)), w.commit(w.secret("eve", dSell, 1, 1)))
			}
			if actions > 0 {
				w.costly("eve", actions)
			}
			w.until(privacy.Phase_PHASE_REVEAL)
			bytes := uint64(0)
			reveals := w.gas(func() {
				for _, s := range all {
					require.NoError(t, w.open(s))
					bytes += uint64(s.order.Size() + 250)
				}
			})
			full := reveals + 10*bytes + 1_000*uint64(len(all))
			dearest := uint64(0)
			calls, used := 0, uint64(0)
			w.until(privacy.Phase_PHASE_SETTLE)
			for room := full / 4; w.now().Phase == privacy.Phase_PHASE_SETTLE && w.round(alice.round).Batch == 0; room += full / 4 {
				for ok := true; ok && used < room; {
					one := w.gas(func() { ok = w.advance("keeper", alice.round, 0) == nil })
					used, dearest = used+one, max(dearest, one)
					if ok {
						calls++
					}
				}
				w.next(1)
			}
			end, _ := w.App.Keepers.MarketPrivacyKeeper.Venues.Get(w.Ctx, dSealed)
			left := end.Schedule(alice.round, w.Height()).EndHeight - w.Height()
			t.Logf("reveals %d gas, %d with their transactions; the keeper used %d in %d calls, the dearest %d, and %d blocks were left; alice bought %d",
				reveals, full, used, calls, dearest, left, w.order(alice).Filled)
			require.EqualValues(t, 100, w.order(alice).Filled)
			require.EqualValues(t, 100, w.order(bob).Filled)
			require.ErrorIs(t, w.advance("keeper", alice.round, 0), pledgeway.ErrState)
		})
	}
}
