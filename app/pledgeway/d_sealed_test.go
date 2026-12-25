package pledgeway_test

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	collateral "github.com/terra-money/core/v2/x/collateral/types"
	intents "github.com/terra-money/core/v2/x/intents/types"
	spot "github.com/terra-money/core/v2/x/marketexecution/types"
	privacy "github.com/terra-money/core/v2/x/marketprivacy/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	policy "github.com/terra-money/core/v2/x/policy/types"
)

const (
	dSealed = "acme/sealed"
	dBuy    = spot.Side_SIDE_BUY
	dSell   = spot.Side_SIDE_SELL
)

// dDark is a market of sealed orders with rounds of 4, 4 and 20 blocks.
type dDark struct{ *dWorld }

// dSecret is an order that only its owner knows.
type dSecret struct {
	name  string
	round uint64
	salt  []byte
	order *intents.MsgSubmitIntent
}

func newDark(t testing.TB, names ...string) *dDark {
	w := darkMarket(t, names...)
	require.NoError(t, w.venue(20))
	return w
}

func darkMarket(t testing.TB, names ...string) *dDark {
	w := &dDark{dNew(t)}
	for _, name := range names {
		w.trader(name)
	}
	w.do(&spot.MsgCreateMarket{Owner: w.who("owner"), Id: dSealed, BaseDenom: dGold, QuoteDenom: Denom, Lot: dn(1_000), Tick: dn(1_000), MinLots: 1, BatchBlocks: 1}, nil)
	w.do(&intents.MsgRegisterType{Publisher: w.who("owner"), Name: "acme/sealed-order", Version: 1, Schema: "acme/sealed-order", Handler: expected.HandlerOrder, FillRule: intents.FillRule_FILL_RULE_PARTIAL}, nil)
	return w
}

// venue seals the market, with a settle phase of so many blocks.
func (w *dDark) venue(settle uint64) error {
	w.t.Helper()
	if err := w.send(&privacy.MsgRegisterVenue{Owner: w.who("owner"), Market: dSealed, Terms: privacy.VenueTerms{CommitBlocks: 4, RevealBlocks: 4, SettleBlocks: settle,
		IntentType: "acme/sealed-order", IntentVersion: 1}}, nil); err != nil {
		return err
	}
	w.do(&privacy.MsgSetVenueActive{Authority: w.Gov(), Market: dSealed, Active: true}, nil)
	w.next(1)
	return nil
}

func (w *dDark) now() privacy.Schedule {
	w.t.Helper()
	v, err := w.App.Keepers.MarketPrivacyKeeper.Venues.Get(w.Ctx, dSealed)
	require.NoError(w.t, err)
	s, started := v.Current(w.Height())
	require.True(w.t, started)
	return s
}

// until goes on to a phase.
func (w *dDark) until(p privacy.Phase) {
	w.t.Helper()
	for w.now().Phase != p {
		w.next(1)
	}
}

func (w *dDark) secret(name string, side spot.Side, lots, price uint64, change ...func(*spot.OrderPayload)) dSecret {
	w.t.Helper()
	s := w.now()
	return dSecret{name, s.Round, bytes.Repeat([]byte{byte(w.ops), byte(w.ops >> 8), 7, 9}, privacy.SaltSize/4),
		w.orderIntent(name, "acme/sealed-order", dSealed, side, lots, price, s.EndHeight, change...)}
}

func (w *dDark) seal(s dSecret) *privacy.MsgCommit {
	w.t.Helper()
	msg, err := privacy.Seal(s.order.Doc, w.who(s.name), dSealed, s.round, s.salt)
	require.NoError(w.t, err)
	return msg
}

func (w *dDark) commit(s dSecret) dSecret { w.t.Helper(); w.do(w.seal(s), nil); return s }

func (w *dDark) round(n uint64) privacy.Round {
	w.t.Helper()
	r, err := w.App.Keepers.MarketPrivacyKeeper.Rounds.Get(w.Ctx, collections.Join(dSealed, n))
	require.NoError(w.t, err)
	return r
}

func (w *dDark) open(s dSecret, change ...func(*privacy.MsgReveal)) error {
	w.t.Helper()
	msg := &privacy.MsgReveal{Sender: w.who("keeper"), Market: dSealed, Round: s.round, Committer: w.who(s.name), Salt: s.salt, Doc: s.order.Doc,
		PublicKey: s.order.PublicKey, Signature: s.order.Signature, SetDigest: w.round(s.round).SetDigest}
	for _, f := range change {
		f(msg)
	}
	return w.send(msg, nil)
}

func (w *dDark) advance(who string, round uint64, limit uint32) error {
	return w.send(&privacy.MsgAdvance{Executor: w.who(who), Market: dSealed, Round: round, Limit: limit}, nil)
}

// finish lets a keeper do all the work of a round within its phase, and
// returns the number of calls that it took.
func (w *dDark) finish(round uint64, limit uint32) (calls int) {
	w.t.Helper()
	w.until(privacy.Phase_PHASE_SETTLE)
	for w.now().Phase == privacy.Phase_PHASE_SETTLE && w.round(round).Batch == 0 {
		for w.advance("keeper", round, limit) == nil {
			calls++
		}
		w.next(1)
	}
	return calls
}

// gas is what a step costs.
func (w *dDark) gas(do func()) uint64 {
	before := w.Ctx.GasMeter().GasConsumed()
	do()
	return w.Ctx.GasMeter().GasConsumed() - before
}

// finishWithin is finish when a block has room for only so much gas. What a
// block leaves counts for the next one, because a real step does not end
// exactly with a block.
func (w *dDark) finishWithin(round, block uint64) (calls int, used uint64) {
	w.t.Helper()
	w.until(privacy.Phase_PHASE_SETTLE)
	for room := block; w.now().Phase == privacy.Phase_PHASE_SETTLE && w.round(round).Batch == 0; room += block {
		for ok := true; ok && used < room; {
			used += w.gas(func() { ok = w.advance("keeper", round, 0) == nil })
			if ok {
				calls++
			}
		}
		w.next(1)
	}
	return calls, used
}

// refuse has a vault promise coins and not pay them: its owner allows no
// payment of more than one unit from now on.
func (w *dDark) refuse(name string) {
	w.t.Helper()
	me := w.who(name)
	w.do(&policy.MsgSetRules{Signer: me, Rules: policy.Rules{Scope: name + "/vault", Admin: me, Reason: "test",
		Budgets: []policy.Budget{{Denom: Denom, Capacity: dn(1), RefillPerBlock: dn(1)}}}}, nil)
}

func (w *dDark) order(s dSecret) spot.Order {
	_, id, err := s.order.Doc.SigningBytes()
	require.NoError(w.t, err)
	o, err := w.App.Keepers.MarketExecutionKeeper.Orders.Get(w.Ctx, id)
	if err != nil {
		return spot.Order{}
	}
	return o
}

// Two very different orders leave the same trace until they are revealed, but
// for the hash.
func TestDASealedOrderTellsNothing(t *testing.T) {
	w := newDark(t, "alice")
	shares := func(o *spot.OrderPayload) { o.Reservation = "alice/later" }
	var traces []string
	for _, s := range []dSecret{w.secret("alice", dBuy, 77_777, 123, shares), w.secret("alice", dSell, 3, 999, shares)} {
		saved, ops := w.Ctx, w.ops
		ctx, _ := saved.CacheContext()
		w.setCtx(ctx)
		msg := w.seal(s)
		h := w.App.MsgServiceRouter().Handler(msg)
		res, err := h(w.Ctx, msg)
		require.NoError(t, err)
		trace := ""
		for _, e := range res.Events {
			trace += e.String() + "\n"
		}
		states := w.State(dStates...)
		for _, name := range dStates {
			trace += states[name] + "\n"
		}
		for _, secret := range [][]byte{s.salt, s.order.Doc.Payload, s.order.Signature} {
			require.NotContains(t, trace, hex.EncodeToString(secret))
			require.NotContains(t, trace, base64.StdEncoding.EncodeToString(secret))
		}
		for i, known := range [][]byte{msg.Hash, w.round(s.round).SetDigest} {
			for _, form := range []string{hex.EncodeToString(known), base64.StdEncoding.EncodeToString(known)} {
				trace = strings.ReplaceAll(trace, form, []string{"HASH", "DIGEST"}[i])
			}
		}
		traces = append(traces, trace)
		w.setCtx(saved)
		w.ops = ops
	}
	require.Contains(t, traces[0], "HASH")
	require.Equal(t, traces[0], traces[1])
}

// Whoever copies a commitment, a reveal or a signature gets nothing for it,
// and the owner's order trades as if nobody had tried.
func TestDSealedOrdersCannotBeTaken(t *testing.T) {
	w := newDark(t, "alice", "bob", "eve")
	alice, bob := w.commit(w.secret("alice", dBuy, 100, 3)), w.commit(w.secret("bob", dSell, 100, 2))
	// Eve sees a hash and commits to it as their own.
	stolen := w.seal(alice)
	stolen.Committer = w.who("eve")
	w.do(stolen, nil)
	// Alice commits to the same order a second time.
	twin := alice
	twin.salt = bytes.Repeat([]byte{42}, privacy.SaltSize)
	w.commit(twin)
	require.Error(t, w.open(alice), "too early, and it would tell everyone")
	require.Error(t, w.send(alice.order, nil), "not in the open")
	w.until(privacy.Phase_PHASE_REVEAL)
	w.do(w.seal(alice), nil)
	late := w.seal(alice)
	late.Hash = bytes.Repeat([]byte{1}, 32)
	require.ErrorIs(t, w.send(late, nil), pledgeway.ErrExpired)

	before := w.State(dStates...)
	for name, change := range map[string]func(*privacy.MsgReveal){
		"another committer": func(m *privacy.MsgReveal) { m.Committer = w.who("eve") },
		"another salt":      func(m *privacy.MsgReveal) { m.Salt = bytes.Repeat([]byte{8}, privacy.SaltSize) },
		"another amount":    func(m *privacy.MsgReveal) { m.Doc.Quantity = m.Doc.Quantity.AddRaw(1) },
		"another principal": func(m *privacy.MsgReveal) { m.Doc.Principal = w.who("eve") },
		"another deadline":  func(m *privacy.MsgReveal) { m.Doc.Deadline.Height++ },
		"another round":     func(m *privacy.MsgReveal) { m.Round++ },
		"another set":       func(m *privacy.MsgReveal) { m.SetDigest = bytes.Repeat([]byte{8}, 32) },
		"no set":            func(m *privacy.MsgReveal) { m.SetDigest = nil },
		"no signature":      func(m *privacy.MsgReveal) { m.Signature, m.PublicKey, m.Sender = nil, nil, w.who("alice") },
		"another signature": func(m *privacy.MsgReveal) { m.Signature, m.PublicKey = bob.order.Signature, bob.order.PublicKey },
	} {
		require.Error(t, w.open(alice, change), name)
	}
	require.Equal(t, before, w.State(dStates...))
	// Eve, who saw alice's reveal on its way, sends it first.
	require.NoError(t, w.open(alice, func(m *privacy.MsgReveal) { m.Sender = w.who("eve") }))
	require.NoError(t, w.open(alice), "again")
	require.ErrorIs(t, w.open(twin), pledgeway.ErrConflict)
	require.NoError(t, w.open(bob))
	for _, taken := range []*intents.MsgSubmitIntent{alice.order, bob.order} {
		require.Error(t, w.send(taken, nil), "a revealed order does not trade in the open")
	}
	require.Error(t, w.send(&spot.MsgSettleBatch{Executor: w.who("eve"), Market: dSealed, Number: 1}, nil))
	w.until(privacy.Phase_PHASE_SETTLE)
	require.Error(t, w.send(alice.order, nil))
	require.NoError(t, w.advance("eve", alice.round, 1))
	require.Error(t, w.send(&spot.MsgSettleBatch{Executor: w.who("eve"), Market: dSealed, Number: 1}, nil), "the round is loaded in part")
	w.reborn()
	w.finish(alice.round, 0)
	require.EqualValues(t, 100, w.order(alice).Filled)
	require.EqualValues(t, 100, w.order(bob).Filled)
	require.EqualValues(t, 100, w.round(alice.round).LoadedBuys*100, "only one of alice's two commitments counts")

	// The next round takes nothing of the last one.
	w.until(privacy.Phase_PHASE_COMMIT)
	next := w.withRound(alice, w.now().Round)
	w.commit(next)
	w.until(privacy.Phase_PHASE_REVEAL)
	before = w.State(dStates...)
	require.Error(t, w.open(next))
	require.NoError(t, w.open(alice), "it is known, and that is all")
	require.Equal(t, before, w.State(dStates...))
	for w.advance("keeper", alice.round, 0) == nil {
	}
	require.Error(t, w.open(alice), "nor once the first round is forgotten")
	before = w.State(dStates...)
	_ = w.send(alice.order, nil)
	require.Equal(t, before, w.State(dStates...), "a finished order is only looked up")
	w.sound()
}

func (w *dDark) withRound(s dSecret, round uint64) dSecret { s.round = round; return s }

// Who calls, in how many steps and in which order the reveals came decides
// nothing.
func TestDTheKeeperOfARoundDecidesNothing(t *testing.T) {
	w := newDark(t, "alice", "bob", "carol", "eve")
	var all []dSecret
	for i, name := range []string{"alice", "bob", "carol", "eve", "alice", "bob", "carol"} {
		side, price := dBuy, uint64(20-i)
		if i%2 == 1 {
			side, price = dSell, uint64(8+i)
		}
		all = append(all, w.commit(w.secret(name, side, uint64(30+i*7), price)))
	}
	w.until(privacy.Phase_PHASE_REVEAL)
	var results []string
	for i, limit := range []uint32{0, 1, 3} {
		saved := w.Ctx
		ctx, _ := saved.CacheContext()
		w.setCtx(ctx)
		for j := range all {
			require.NoError(t, w.open(all[(j*3+i)%len(all)]))
		}
		w.finish(all[0].round, limit)
		result := ""
		for _, s := range all {
			o := w.order(s)
			result += fmt.Sprintf("%s %d of %d %s, has %d gold\n", s.name, o.Filled, o.Terms.Lots, o.State, w.has(w.who(s.name), dGold))
		}
		results = append(results, result)
		w.setCtx(saved)
	}
	require.Equal(t, results[0], results[1])
	require.Equal(t, results[0], results[2])
}

// Eve fills a round with orders that never trade: some are not revealed, many
// share one reservation, others lose their funds after the reveal, and others
// ask for more lots than there are. The rest trades within the round, and
// nobody's money stays locked.
func TestDASealedRoundCannotBeStalled(t *testing.T) {
	w := newDark(t, "alice", "bob", "eve")
	alice, bob := w.commit(w.secret("alice", dBuy, 100, 3)), w.commit(w.secret("bob", dSell, 100, 2))
	most := sdk.NewCoin(Denom, dn(1_000*4*1_000).MulRaw(1_001).QuoRaw(1_000))
	shared := w.reserve("eve", most)
	for range 20 {
		w.commit(w.secret("eve", dBuy, 1, 1))
	}
	var bad, gone []dSecret
	for i := range 160 {
		bad = append(bad, w.commit(w.secret("eve", dBuy, 1_000, 4, func(o *spot.OrderPayload) {
			switch {
			case i < 80:
				o.Reservation = shared
			case i >= 120:
				o.MinLots = 1_000
			}
		})))
		if i >= 80 && i < 120 {
			gone = append(gone, bad[i])
		}
	}
	w.until(privacy.Phase_PHASE_REVEAL)
	reveals := w.gas(func() {
		for _, s := range append(bad, alice, bob) {
			require.NoError(t, w.open(s))
		}
	})
	for _, s := range gone {
		o, err := spot.DecodeOrder(s.order.Doc)
		require.NoError(t, err)
		w.do(&collateral.MsgRelease{Owner: w.who("eve"), Reservation: o.Reservation}, nil)
	}
	calls := 0
	work := w.gas(func() { calls = w.finish(alice.round, 0) })
	r := w.round(alice.round)
	t.Logf("%d calls, %d dropped. The reveals used %d gas and the keeper %d", calls, r.Dropped, reveals, work)
	// Whoever wants to keep the keepers busy has to pay for more than they do.
	require.Less(t, work, reveals)
	require.EqualValues(t, 100, w.order(bob).Filled)
	w.sound()
	w.reborn()
	// After the round everything is free again, and gone.
	for w.now().Round == alice.round {
		w.next(1)
	}
	for w.advance("eve", alice.round, 0) == nil {
	}
	r = w.round(alice.round)
	require.Equal(t, r.Commitments, r.Removed)
	for _, name := range []string{"alice", "bob"} {
		for _, d := range []string{Denom, dGold} {
			v, err := w.App.Keepers.CollateralKeeper.Ledgers.Get(w.Ctx, collections.Join(name+"/vault", d))
			if err == nil {
				require.True(t, v.Reserved.IsZero(), "%s has %s locked", name, d)
			}
		}
	}
	w.sound()
}

// A hundred orders of one lot at a better price are a whole batch. They must
// not be all that a round trades, also when the chain restarts after every step.
func TestDDustCannotTakeAWholeRound(t *testing.T) {
	w := newDark(t, "alice", "bob", "eve")
	for i := range 2 {
		w.until(privacy.Phase_PHASE_COMMIT)
		alice, bob := w.commit(w.secret("alice", dBuy, 10_000, 3)), w.commit(w.secret("bob", dSell, 10_000, 2))
		all := []dSecret{alice, bob}
		for range 100 {
			all = append(all, w.commit(w.secret("eve", dBuy, 1, 4)))
		}
		w.until(privacy.Phase_PHASE_REVEAL)
		for _, s := range all {
			require.NoError(t, w.open(s))
		}
		w.until(privacy.Phase_PHASE_SETTLE)
		for i > 0 && w.round(alice.round).Batch == 0 && w.now().Phase == privacy.Phase_PHASE_SETTLE {
			require.NoError(t, w.advance("keeper", alice.round, 0))
			w.reborn()
		}
		w.finish(alice.round, 0)
		t.Logf("alice bought %d and bob sold %d of 10,000 lots", w.order(alice).Filled, w.order(bob).Filled)
		require.GreaterOrEqual(t, w.order(bob).Filled, uint64(9_900), "a hundred lots kept 10,000 from trading")
	}
}

// Carol bids high for everything and does not pay. That is known only when
// the round has its price and has begun to trade. Alice and bob agree with
// each other, and eve trades with nobody but themselves.
func TestDAnOrderThatDoesNotPayMakesNoPrice(t *testing.T) {
	for name, late := range map[string]bool{"known before the reveals": false, "decided after the search began": true} {
		t.Run(name, func(t *testing.T) {
			w := newDark(t, "alice", "bob", "eve", "carol")
			w.until(privacy.Phase_PHASE_COMMIT)
			alice, bob := w.commit(w.secret("alice", dBuy, 10_000, 3)), w.commit(w.secret("bob", dSell, 10_000, 2))
			phantom := w.commit(w.secret("carol", dBuy, 10_000, 9))
			all := []dSecret{alice, bob, phantom, w.commit(w.secret("eve", dSell, 100, 1))}
			for range 100 {
				all = append(all, w.commit(w.secret("eve", dBuy, 1, 10)))
			}
			if !late {
				w.refuse("carol")
			}
			w.until(privacy.Phase_PHASE_REVEAL)
			for _, s := range all {
				require.NoError(t, w.open(s))
			}
			if late {
				w.until(privacy.Phase_PHASE_SETTLE)
				for w.round(alice.round).Search == nil {
					if w.advance("keeper", alice.round, 0) != nil {
						w.next(1)
					}
					require.Zero(t, w.round(alice.round).Price)
				}
				w.refuse("carol")
			}
			w.finish(alice.round, 0)
			t.Logf("price %d, alice bought %d, bob sold %d and carol bought %d of 10,000 lots", w.round(alice.round).Price,
				w.order(alice).Filled, w.order(bob).Filled, w.order(phantom).Filled)
			w.sound()
			require.Zero(t, w.order(phantom).Filled)
			require.GreaterOrEqual(t, w.order(bob).Filled, uint64(9_900))
		})
	}
}

// Many orders that do not pay stand in front. The round has to get past them
// in blocks that are as full as those that revealed them.
func TestDOrdersThatDoNotPayCannotStallARound(t *testing.T) {
	w := newDark(t, "alice", "bob", "carol")
	w.until(privacy.Phase_PHASE_COMMIT)
	alice, bob := w.commit(w.secret("alice", dBuy, 100, 3)), w.commit(w.secret("bob", dSell, 100, 2))
	all := []dSecret{alice, bob}
	for range 200 {
		all = append(all, w.commit(w.secret("carol", dBuy, 1, 4)))
	}
	w.refuse("carol")
	w.flood(all, alice, bob, 100)
}

// flood reveals the orders in full blocks and requires that the round still
// finishes.
func (w *dDark) flood(all []dSecret, alice, bob dSecret, lots uint64) {
	w.t.Helper()
	w.until(privacy.Phase_PHASE_REVEAL)
	reveals := w.gas(func() {
		for _, s := range all {
			require.NoError(w.t, w.open(s))
		}
	})
	calls, used := w.finishWithin(alice.round, reveals/4)
	r := w.round(alice.round)
	w.t.Logf("%d reveals used %d gas. The keeper used %d in %d calls, for %d batches. Alice bought %d and bob sold %d lots",
		len(all), reveals, used, calls, r.Batches, w.order(alice).Filled, w.order(bob).Filled)
	w.sound()
	require.EqualValues(w.t, lots, w.order(alice).Filled)
	require.EqualValues(w.t, lots, w.order(bob).Filled)
}

// A settle phase that is too short for a flood is refused, or the round
// finishes in it all the same.
func TestDAShortSettlePhaseIsRefusedOrEnough(t *testing.T) {
	for _, settle := range []uint64{2, 4, 8, 20} {
		t.Run(fmt.Sprintf("%d blocks after 4 to reveal", settle), func(t *testing.T) {
			w := darkMarket(t, "alice", "bob", "eve")
			if err := w.venue(settle); err != nil {
				t.Logf("refused: %v", err)
				return
			}
			w.until(privacy.Phase_PHASE_COMMIT)
			alice, bob := w.commit(w.secret("alice", dBuy, 100, 3)), w.commit(w.secret("bob", dSell, 100, 2))
			all := []dSecret{alice, bob}
			for range 150 {
				all = append(all, w.commit(w.secret("eve", dBuy, 1, 4)), w.commit(w.secret("eve", dSell, 1, 1)))
			}
			w.flood(all, alice, bob, 100)
		})
	}
}

// The market's owner stops it in the middle of a round. The orders do not
// trade and their owners get their funds without anybody's help.
func TestDAPausedRoundFreesItsOrders(t *testing.T) {
	w := newDark(t, "alice", "bob")
	alice, bob := w.commit(w.secret("alice", dBuy, 100, 3)), w.commit(w.secret("bob", dSell, 100, 2))
	w.until(privacy.Phase_PHASE_REVEAL)
	require.NoError(t, w.open(alice))
	require.NoError(t, w.open(bob))
	w.until(privacy.Phase_PHASE_SETTLE)
	require.NoError(t, w.advance("keeper", alice.round, 0))
	w.do(&spot.MsgPauseMarket{Owner: w.who("owner"), Market: dSealed, Paused: true}, nil)
	w.next(1)
	require.ErrorIs(t, w.advance("keeper", alice.round, 0), pledgeway.ErrHeld)
	w.do(&spot.MsgCancelOrder{Principal: w.who("alice"), OrderId: w.order(alice).Id}, nil)
	for w.now().Round == alice.round {
		w.next(1)
	}
	w.do(&intents.MsgExpireIntent{Signer: w.who("bob"), IntentId: w.order(bob).Id}, nil)
	for _, s := range []dSecret{alice, bob} {
		o, err := spot.DecodeOrder(s.order.Doc)
		require.NoError(t, err)
		r, err := w.App.Keepers.CollateralKeeper.Reservations.Get(w.Ctx, o.Reservation)
		if err == nil {
			require.True(t, r.Remaining.IsZero() || w.send(&collateral.MsgRelease{Owner: w.who(s.name), Reservation: o.Reservation}, nil) == nil, "%s's funds are stuck", s.name)
		}
	}
	for w.advance("keeper", alice.round, 0) == nil {
	}
	w.sound()
}
