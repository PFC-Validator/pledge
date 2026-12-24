package keeper_test

import (
	"bytes"
	"encoding/hex"
	"testing"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	collateral "github.com/terra-money/core/v2/x/collateral/types"
	"github.com/terra-money/core/v2/x/marketapps/appstest"
	marketexecution "github.com/terra-money/core/v2/x/marketexecution/types"
	"github.com/terra-money/core/v2/x/marketprivacy/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

func TestSealedBatch(t *testing.T) {
	f := newFixture(t)
	a, b := f.seal(alice, buy, 5, 100), f.seal(bob, sell, 3, 90)
	f.Restart()
	f.toReveal()
	// They are revealed in the other order.
	sold, bought := f.reveal(b), f.reveal(a)
	f.Restart()
	f.toSettle()
	r := f.mustAdvance(1)
	require.Equal(t, []uint32{1, 1}, []uint32{r.LoadedBuys, r.LoadedSells})
	_, err := f.advance(1, 0)
	require.ErrorIs(t, err, pledgeway.ErrState, "a round is not settled in the block that loads it")
	f.Block()
	f.Restart()
	r = f.mustAdvance(1)
	require.EqualValues(t, 1, r.Batch)
	require.EqualValues(t, 3, f.order(sold).Filled)
	require.EqualValues(t, 3, f.order(bought).Filled)

	batch, err := f.Exec.Markets.Get(f.Ctx, sealed)
	require.NoError(t, err)
	paid := int64(3 * batch.LastPrice * appstest.Tick)
	require.Equal(t, int64(appstest.Endowment)-paid-share(paid, 10), f.Has(alice, appstest.USD))
	require.Equal(t, int64(appstest.Endowment)-3*appstest.Lot-share(3*appstest.Lot, 10), f.Has(bob, appstest.Luna))
	require.Equal(t, share(paid, 10), f.Community(appstest.USD), "the community fee is paid as in any other market")
	require.Equal(t, share(3*appstest.Lot, 10), f.Community(appstest.Luna))
	f.Refused(pledgeway.ErrState, func() error { _, err := f.advance(1, 0); return err })
	f.Sound()

	f.toNext()
	r = f.mustAdvance(1)
	require.EqualValues(t, 2, r.Removed)
	require.False(t, f.order(bought).IsOpen())
	require.Zero(t, f.Reserved(alice, appstest.USD))
	require.Zero(t, f.Reserved(bob, appstest.Luna))
	f.Refused(pledgeway.ErrState, func() error { _, err := f.advance(1, 0); return err })
	f.Restart()
	f.Sound()
	require.EqualValues(t, 1, f.round(1).Batch, "the round stays as a receipt")
}

// TestCommitmentHidesTheOrder looks at everything that a commitment leaves in
// state and events.
func TestCommitmentHidesTheOrder(t *testing.T) {
	f := newFixture(t)
	s := f.draft(alice, buy, 7, 123)
	s.committer = solver.Addr
	before := map[string]bool{}
	for _, entry := range f.Dump() {
		before[entry] = true
	}
	events := len(f.Ctx.EventManager().Events())
	require.NoError(t, f.commit(s))
	order, err := s.doc.Marshal()
	require.NoError(t, err)
	var added []string
	for _, entry := range f.Dump() {
		if !before[entry] {
			added = append(added, entry)
		}
	}
	require.Len(t, added, 3, "the round, the commitment and its index")
	for _, e := range f.Ctx.EventManager().Events()[events:] {
		for _, a := range e.Attributes {
			added = append(added, a.Value, hex.EncodeToString([]byte(a.Value)))
		}
	}
	for _, public := range added {
		for name, private := range map[string][]byte{"order": order, "payload": s.doc.Payload, "salt": s.salt, "principal": []byte(alice.Addr), "nonce": []byte(s.doc.Nonce)} {
			require.NotContains(t, public, hex.EncodeToString(private), name)
			require.NotContains(t, public, string(private), name)
		}
	}
	// The same order gives another commitment with another salt, so a list of
	// likely orders does not help.
	first, err := types.Seal(s.doc, s.committer, sealed, 1, s.salt)
	require.NoError(t, err)
	second, err := types.Seal(s.doc, s.committer, sealed, 1, bytes.Repeat([]byte{1}, types.SaltSize))
	require.NoError(t, err)
	require.NotEqual(t, first.Hash, second.Hash)
	_, err = types.Seal(s.doc, s.committer, sealed, 1, s.salt[1:])
	require.Error(t, err, "a short salt")

	f.toReveal()
	require.NotEmpty(t, f.reveal(s), "someone else can commit and reveal for the principal")
}

// TestRevealMatchesExactly changes one thing at a time.
func TestRevealMatchesExactly(t *testing.T) {
	f := newFixture(t)
	s, other := f.seal(alice, buy, 5, 100), f.seal(bob, sell, 5, 100)
	f.toReveal()
	change := func(do func(m *types.MsgReveal)) func() error {
		m := f.opening(s)
		do(m)
		return func() error { return f.try(m) }
	}
	payload := func(do func(p *marketexecution.OrderPayload)) func(m *types.MsgReveal) {
		return func(m *types.MsgReveal) {
			p, err := marketexecution.DecodeOrder(m.Doc)
			require.NoError(t, err)
			do(&p)
			m.Doc.Payload, err = p.Marshal()
			require.NoError(t, err)
			m.Signature = f.Sign(alice, m.Doc)
		}
	}
	for name, do := range map[string]func(m *types.MsgReveal){
		"salt":      func(m *types.MsgReveal) { m.Salt = bytes.Repeat([]byte{7}, 32) },
		"committer": func(m *types.MsgReveal) { m.Committer = bob.Addr },
		"nonce":     func(m *types.MsgReveal) { m.Doc.Nonce = "x"; m.Signature = f.Sign(alice, m.Doc) },
		"quantity": func(m *types.MsgReveal) {
			m.Doc.Quantity = m.Doc.Quantity.AddRaw(1)
			m.Signature = f.Sign(alice, m.Doc)
		},
		"deadline":    func(m *types.MsgReveal) { m.Doc.Deadline.Height++; m.Signature = f.Sign(alice, m.Doc) },
		"principal":   func(m *types.MsgReveal) { m.Doc.Principal = bob.Addr; m.Signature = f.Sign(bob, m.Doc) },
		"other order": func(m *types.MsgReveal) { m.Doc = other.doc },
		"price":       payload(func(p *marketexecution.OrderPayload) { p.Price++ }),
		"lots":        payload(func(p *marketexecution.OrderPayload) { p.Lots-- }),
		"side":        payload(func(p *marketexecution.OrderPayload) { p.Side = sell }),
		"fee":         payload(func(p *marketexecution.OrderPayload) { p.Fee.Bps = 0 }),
		"beneficiary": payload(func(p *marketexecution.OrderPayload) { p.Beneficiary = bob.Addr }),
		"reservation": payload(func(p *marketexecution.OrderPayload) { p.Reservation = "bob/r" }),
	} {
		t.Run(name, func(t *testing.T) { f.Refused(pledgeway.ErrNotFound, change(do)) })
	}
	f.Refused(pledgeway.ErrNotFound, change(func(m *types.MsgReveal) { m.Round = 2 }))
	f.Refused(pledgeway.ErrUnauthorized, change(func(m *types.MsgReveal) { m.Signature = bytes.Repeat([]byte{1}, 64) }))
	f.Refused(pledgeway.ErrUnauthorized, change(func(m *types.MsgReveal) { m.Signature = nil }))
	f.Refused(pledgeway.ErrUnauthorized, change(func(m *types.MsgReveal) { m.Sender, m.PublicKey, m.Signature = alice.Addr, nil, nil }))
	f.Refused(pledgeway.ErrConflict, change(func(m *types.MsgReveal) { m.SetDigest = bytes.Repeat([]byte{1}, 32) }))
	f.Refused(nil, change(func(m *types.MsgReveal) { m.Salt = nil }))

	id := f.reveal(s)
	res, err := f.msg().Reveal(f.Ctx, f.opening(s))
	require.NoError(t, err)
	require.Equal(t, types.MsgRevealResponse{IntentId: id, Existing: true}, *res)
	require.EqualValues(t, 1, f.round(1).Reveals)
}

func TestCopiedCommitmentIsUseless(t *testing.T) {
	f := newFixture(t)
	s := f.seal(alice, buy, 5, 100)
	hash, err := types.Seal(s.doc, alice.Addr, sealed, 1, s.salt)
	require.NoError(t, err)
	hash.Committer = bob.Addr
	_, err = f.msg().Commit(f.Ctx, hash)
	require.NoError(t, err, "the copy cannot be told apart yet")
	f.toReveal()
	open := f.opening(s)
	open.Committer = bob.Addr
	f.Refused(pledgeway.ErrNotFound, func() error { return f.try(open) })
	f.reveal(s)
}

func TestSameOrderTwice(t *testing.T) {
	f := newFixture(t)
	s := f.seal(alice, buy, 5, 100)
	again := s
	again.salt = bytes.Repeat([]byte{3}, 32)
	require.NoError(t, f.commit(again))
	res, err := f.msg().Commit(f.Ctx, must(types.Seal(s.doc, s.committer, sealed, 1, s.salt)))
	require.NoError(t, err)
	require.Equal(t, types.MsgCommitResponse{Sequence: 1, Existing: true}, *res)
	f.toReveal()
	f.reveal(s)
	f.Refused(pledgeway.ErrConflict, func() error { return f.try(f.opening(again)) })
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// TestWithheldReveal has many orders that are never opened. The others trade
// on time, and the next round does not notice.
func TestWithheldReveal(t *testing.T) {
	f := newFixture(t)
	a, b := f.seal(alice, buy, 5, 100), f.seal(bob, sell, 5, 100)
	var withheld []secret
	for range 60 {
		// Nothing backs these. A commitment holds no funds, not even its own.
		s := a
		s.trader, s.committer, s.salt = carol, carol.Addr, pledgeway.Hash([]byte(f.ID()))
		require.NoError(t, f.commit(s))
		withheld = append(withheld, s)
	}
	require.Zero(t, f.Reserved(carol, appstest.USD))
	f.toReveal()
	f.reveal(a)
	f.reveal(b)
	r := f.finish(1)
	require.EqualValues(t, 1, r.Batch)
	require.Equal(t, []uint64{62, 2}, []uint64{r.Commitments, r.Reveals})
	f.Refused(pledgeway.ErrExpired, func() error { return f.try(f.opening(withheld[0])) })

	f.toNext()
	c, d := f.seal(alice, buy, 1, 100), f.seal(bob, sell, 1, 100)
	f.toReveal()
	f.reveal(c)
	f.reveal(d)
	require.EqualValues(t, 2, f.finish(2).Batch, "round 1 was not cleaned up, and round 2 settles")

	// Cleaning up is bounded and goes on where it stopped.
	res, err := f.advance(1, 25)
	require.NoError(t, err)
	require.EqualValues(t, 25, res.Handled)
	f.Restart()
	require.EqualValues(t, 62, f.mustAdvance(1).Removed)
	f.Sound()
}

func TestPhases(t *testing.T) {
	f := newFixture(t)
	s := f.seal(alice, buy, 5, 100)
	next := s
	next.round = 2
	f.Refused(pledgeway.ErrState, func() error { return f.commit(next) })
	f.Refused(pledgeway.ErrState, func() error { return f.try(f.opening(s)) })
	f.Refused(pledgeway.ErrState, func() error { _, err := f.advance(1, 0); return err })
	early := f.opening(s)
	f.At(f.now().RevealHeight - 1)
	late := f.draft(bob, sell, 5, 100)
	require.NoError(t, f.commit(late), "the last block of the commit phase")
	f.toReveal()
	f.Refused(pledgeway.ErrConflict, func() error { return f.try(early) })
	missed := s
	missed.salt = bytes.Repeat([]byte{9}, 32)
	f.Refused(pledgeway.ErrExpired, func() error { return f.commit(missed) })
	f.reveal(s)
	f.Refused(pledgeway.ErrState, func() error { _, err := f.advance(1, 0); return err })
	f.At(f.now().SettleHeight - 1)
	f.reveal(late)
	require.EqualValues(t, 1, f.finish(1).Batch)
	f.toNext()
	f.Refused(pledgeway.ErrExpired, func() error { return f.commit(missed) })
	f.Refused(pledgeway.ErrNotFound, func() error { _, err := f.advance(2, 0); return err })
	require.EqualValues(t, 2, f.now().Round)
}

// TestWholeSetSettles loads a round over two blocks. The batch has to wait for
// the block after the last order, or it would trade without that order.
func TestWholeSetSettles(t *testing.T) {
	f := newFixture(t)
	first, second, other := f.seal(alice, buy, 10, 100), f.seal(bob, sell, 5, 100), f.seal(carol, sell, 5, 100)
	f.toReveal()
	for _, s := range []secret{first, second, other} {
		f.reveal(s)
	}
	f.At(f.now().SettleHeight)
	_, err := f.advance(1, 2)
	require.NoError(t, err)
	f.Block()
	require.Equal(t, f.height(), f.mustAdvance(1).LoadedHeight)
	f.Refused(pledgeway.ErrState, func() error { _, err := f.advance(1, 0); return err })
	f.Block()
	require.EqualValues(t, 1, f.mustAdvance(1).Batch)
	for _, seller := range []appstest.Account{bob, carol} {
		require.EqualValues(t, appstest.Endowment-5*appstest.Lot-5, f.Has(seller, appstest.Luna), "every order is in the batch")
	}
}

// TestSmallOrdersDoNotDisplaceALargeOne has more small buyers at a better price
// than several batches take. Everyone trades, and at one price.
func TestSmallOrdersDoNotDisplaceALargeOne(t *testing.T) {
	f := newFixture(t)
	f.limitBatch(2)
	large, other := f.seal(alice, buy, 1_000, 100), f.seal(bob, sell, 900, 90)
	small := make([]secret, 7)
	for i := range small {
		small[i] = f.seal(carol, buy, 1, 200)
	}
	f.toReveal()
	bought, sold := f.reveal(large), f.reveal(other)
	for _, s := range small {
		f.reveal(s)
	}
	f.toSettle()
	require.EqualValues(t, 8, f.mustAdvance(1).LoadedBuys)
	f.Block()
	// The first steps only look for the price.
	r := f.mustAdvance(1)
	require.NotNil(t, r.Search)
	require.Zero(t, r.Price)
	for r.Batches == 0 {
		f.Restart()
		r = f.mustAdvance(1)
	}
	price := r.Price
	require.Zero(t, r.Batch, "the round goes on")
	// Nobody can take back an order that made the price.
	f.Refused(pledgeway.ErrHeld, func() error {
		_, _, err := f.Exec.CancelOrder(f.Ctx, &marketexecution.MsgCancelOrder{Principal: alice.Addr, OrderId: bought})
		return err
	})
	f.Restart()
	f.Block()
	r = f.trade(1)
	require.Equal(t, price, r.Price)
	require.EqualValues(t, 893, f.order(bought).Filled)
	require.EqualValues(t, 900, f.order(sold).Filled)
	require.EqualValues(t, 100, price, "alice is left over in part")
	require.Greater(t, r.Batches, uint64(3))
	for n := range r.Batches {
		require.Equal(t, price, must(f.Exec.Batches.Get(f.Ctx, collections.Join(sealed, r.Batch-n))).Price)
	}
	_, _, err := f.Exec.CancelOrder(f.Ctx, &marketexecution.MsgCancelOrder{Principal: alice.Addr, OrderId: bought})
	require.NoError(t, err, "the settlement is over")
	f.Sound()
}

// TestFailingOrderMakesNoPrice has the best buyer unable to receive anything.
// The price is found again without that order.
func TestFailingOrderMakesNoPrice(t *testing.T) {
	f := newFixture(t)
	bad, a, b := f.seal(carol, buy, 10, 300), f.seal(alice, buy, 10, 100), f.seal(bob, sell, 10, 90)
	f.toReveal()
	failing, bought := f.reveal(bad), f.reveal(a)
	f.reveal(b)
	f.toSettle()
	f.mustAdvance(1)
	f.Block()
	f.Bank.Fail = func(_, to string, _ sdk.Coin) error {
		if to == carol.Addr {
			return pledgeway.ErrNotAllowed
		}
		return nil
	}
	r := f.mustAdvance(1)
	require.Zero(t, r.Price)
	require.Equal(t, marketexecution.ReasonSettlementFails, f.order(failing).Reason)
	r = f.mustAdvance(1)
	require.EqualValues(t, 95, r.Price)
	require.EqualValues(t, 1, r.Batch)
	require.EqualValues(t, 10, f.order(bought).Filled)
	f.Sound()
}

// TestUnmetMinimumMakesNoPrice has a buyer at the best price that wants more
// than there is, behind as many small orders as a batch takes.
func TestUnmetMinimumMakesNoPrice(t *testing.T) {
	f := newFixture(t)
	f.limitBatch(1)
	greedy := f.draft(carol, buy, 1_000, 300)
	p := must(marketexecution.DecodeOrder(greedy.doc))
	p.MinLots = p.Lots
	greedy.doc.Payload = must(p.Marshal())
	require.NoError(t, f.commit(greedy))
	all := []secret{greedy, f.seal(carol, buy, 1, 200), f.seal(alice, buy, 10, 100), f.seal(bob, sell, 11, 90)}
	f.toReveal()
	var ids []string
	for _, s := range all {
		ids = append(ids, f.reveal(s))
	}
	r := f.finish(1)
	require.EqualValues(t, 95, r.Price)
	for i, lots := range []uint64{0, 1, 10, 11} {
		require.Equal(t, lots, f.order(ids[i]).Filled)
	}
	f.Sound()
}

// TestOrderOfAnotherRound commits an order that could trade later than its
// round, or that is for another market or type.
func TestOrderOfAnotherRound(t *testing.T) {
	f := newFixture(t)
	f.Type("desk/other", 1, expected.HandlerOrder)
	end := f.now().EndHeight
	later, elsewhere, foreign := f.draft(alice, buy, 5, 100), f.draft(alice, buy, 5, 100), f.draft(alice, buy, 5, 100)
	later.doc = f.Order(alice, sealed, buy, 5, 100, end+10)
	elsewhere.doc = f.Order(alice, appstest.Market, buy, 5, 100, end)
	foreign.doc.Type, foreign.doc.SchemaHash = "desk/other", pledgeway.Hash([]byte("desk/other"))
	for _, s := range []secret{later, elsewhere, foreign} {
		require.NoError(t, f.commit(s))
	}
	f.toReveal()
	for _, s := range []secret{later, elsewhere, foreign} {
		f.Refused(nil, func() error { return f.try(f.opening(s)) })
	}
}

// TestNoWayAround tries to use a sealed market like an open one.
func TestNoWayAround(t *testing.T) {
	f := newFixture(t)
	open := f.Order(alice, sealed, buy, 5, 100, 10_000)
	f.Refused(pledgeway.ErrNotAllowed, func() error { _, err := f.Submit(alice, open); return err })
	settle := func(market string, number uint64) error {
		_, err := f.Exec.SettleBatch(f.Ctx, &marketexecution.MsgSettleBatch{Executor: solver.Addr, Market: market, Number: number})
		return err
	}
	a, b := f.seal(alice, buy, 5, 100), f.seal(bob, sell, 5, 100)
	f.toReveal()
	f.reveal(a)
	f.reveal(b)
	f.toSettle()
	_, err := f.advance(1, 1)
	require.NoError(t, err)
	f.Block()
	// Only one side is in the book, and nobody can settle before the other.
	f.Refused(nil, func() error { return settle(sealed, 1) })
	f.mustAdvance(1)
	f.Block()
	require.True(t, pledgeway.IsTerminal(f.Refused(pledgeway.ErrNotAllowed, func() error { return settle(sealed, 1) })))
	require.EqualValues(t, 1, f.mustAdvance(1).Batch)

	// The other market still works in the open.
	for side, who := range map[marketexecution.Side]appstest.Account{buy: alice, sell: bob} {
		_, err := f.Submit(who, f.Order(who, appstest.Market, side, 2, 50, 10_000))
		require.NoError(t, err)
	}
	f.Block()
	require.NoError(t, settle(appstest.Market, 1))
	f.Sound()
}

// TestLostFunding takes the means of revealed orders away before they are
// loaded. The rest of the round trades.
func TestLostFunding(t *testing.T) {
	f := newFixture(t)
	a, b, c, d := f.seal(alice, buy, 5, 100), f.seal(bob, sell, 5, 100), f.seal(carol, sell, 5, 80), f.seal(carol, sell, 5, 70)
	f.toReveal()
	for _, s := range []secret{a, b, c} {
		f.reveal(s)
	}
	cancelled := f.reveal(d)
	order := must(marketexecution.DecodeOrder(c.doc))
	_, err := f.Funds.Release(f.Ctx, &collateral.MsgRelease{Owner: carol.Addr, Reservation: order.Reservation})
	require.NoError(t, err)
	_, _, err = f.Exec.CancelOrder(f.Ctx, &marketexecution.MsgCancelOrder{Principal: carol.Addr, OrderId: cancelled})
	require.NoError(t, err)
	r := f.finish(1)
	require.EqualValues(t, 1, r.Batch)
	require.EqualValues(t, 2, r.Dropped)
	require.Equal(t, "pledgeway/6", f.got(1, 3).Reason)
	require.Equal(t, "pledgeway/4", f.got(1, 4).Reason)
	f.Restart()
	f.Sound()
}

func TestRevealNeedsFundsNow(t *testing.T) {
	f := newFixture(t)
	s := f.seal(alice, buy, 5, 100)
	order := must(marketexecution.DecodeOrder(s.doc))
	_, err := f.Funds.Release(f.Ctx, &collateral.MsgRelease{Owner: alice.Addr, Reservation: order.Reservation})
	require.NoError(t, err)
	f.toReveal()
	f.Refused(pledgeway.ErrInsufficient, func() error { return f.try(f.opening(s)) })
}

// TestPriority has batches of one order of each side.
func TestPriority(t *testing.T) {
	f := newFixture(t)
	f.limitBatch(1)
	first, second, worse := f.seal(alice, buy, 1, 100), f.seal(carol, buy, 1, 100), f.seal(carol, buy, 1, 99)
	s := f.seal(bob, sell, 1, 90)
	f.toReveal()
	// The order of reveals, which everyone can see, does not count.
	late := []string{f.reveal(worse), f.reveal(second)}
	won := f.reveal(first)
	f.reveal(s)
	r := f.finish(1)
	require.EqualValues(t, 3, r.LoadedBuys)
	require.EqualValues(t, 1, f.order(won).Filled)
	for _, id := range late {
		require.Zero(t, f.order(id).Filled)
	}
	f.toNext()
	f.mustAdvance(1)
	require.EqualValues(t, 4, f.round(1).Removed)
}

// TestLeftovers has a round whose orders nobody took out of the book. They
// must not use up the places of the next round.
func TestLeftovers(t *testing.T) {
	f := newFixture(t)
	f.limitBatch(1)
	old := f.seal(alice, buy, 5, 200)
	f.toReveal()
	stale := f.reveal(old)
	f.toSettle()
	f.mustAdvance(1)
	f.Block()
	f.Refused(pledgeway.ErrState, func() error { _, err := f.advance(1, 0); return err })
	f.toNext()
	a, b := f.seal(carol, buy, 1, 100), f.seal(bob, sell, 1, 100)
	f.toReveal()
	f.reveal(a)
	f.reveal(b)
	require.EqualValues(t, 1, f.finish(2).Batches)
	require.False(t, f.order(stale).IsOpen())
	require.Zero(t, f.Reserved(alice, appstest.USD), "the funds of the old order are free")
	require.Equal(t, types.RevealState_REVEAL_STATE_CLOSED, f.got(1, 1).State)
	f.Restart()
	f.mustAdvance(1)
	f.Sound()
}

// TestStoppedRound cannot be settled in time. It ends without a trade and
// gives the funds back.
func TestStoppedRound(t *testing.T) {
	f := newFixture(t)
	a, b := f.seal(alice, buy, 5, 100), f.seal(bob, sell, 5, 100)
	f.toReveal()
	f.reveal(a)
	f.reveal(b)
	require.NoError(t, f.Exec.PauseMarket(f.Ctx, &marketexecution.MsgPauseMarket{Owner: desk.Addr, Market: sealed, Paused: true}))
	f.toSettle()
	f.mustAdvance(1)
	f.Block()
	f.Refused(pledgeway.ErrHeld, func() error { _, err := f.advance(1, 0); return err })
	require.NotZero(t, f.Reserved(alice, appstest.USD))
	f.toNext()
	require.NoError(t, f.Exec.PauseMarket(f.Ctx, &marketexecution.MsgPauseMarket{Owner: desk.Addr, Market: sealed}))
	r := f.mustAdvance(1)
	require.Zero(t, r.Batch)
	require.Zero(t, f.Reserved(alice, appstest.USD)+f.Reserved(bob, appstest.Luna))
	require.EqualValues(t, appstest.Endowment, f.Has(alice, appstest.USD))
	f.Sound()
}

func TestFeeChange(t *testing.T) {
	f := newFixture(t)
	a, b := f.seal(alice, buy, 5, 100), f.seal(bob, sell, 5, 100)
	f.toReveal()
	f.reveal(a)
	f.SetFee(20)
	f.Refused(pledgeway.ErrNotAllowed, func() error { return f.try(f.opening(b)) })
	f.toSettle()
	r := f.mustAdvance(1)
	require.EqualValues(t, 1, r.Dropped, "nobody pays a fee they did not sign")
}

func TestActivation(t *testing.T) {
	f := newFixture(t)
	f.Refused(pledgeway.ErrUnauthorized, func() error { return f.activate(desk.Addr, false) })
	a, b := f.seal(alice, buy, 5, 100), f.seal(bob, sell, 5, 100)
	require.NoError(t, f.activate(gov, false))
	f.Refused(pledgeway.ErrHeld, func() error { return f.commit(f.quiet(a)) })
	f.toReveal()
	f.reveal(a)
	f.reveal(b)
	require.EqualValues(t, 1, f.finish(1).Batch, "a stopped venue finishes what it has")
	require.NoError(t, f.activate(gov, true))
	f.toNext()
	require.EqualValues(t, 2, f.now().Round)
	f.seal(alice, buy, 5, 100)
}

// quiet is the same order with another salt.
func (f *fixture) quiet(s secret) secret {
	s.salt = pledgeway.Hash([]byte(f.ID()))
	return s
}

func TestRegistration(t *testing.T) {
	f := newFixture(t)
	require.NoError(t, f.register(desk.Addr, sealed, terms), "the same request again")
	other := terms
	other.CommitBlocks++
	f.Refused(pledgeway.ErrConflict, func() error { return f.register(desk.Addr, sealed, other) })
	f.Refused(pledgeway.ErrNotFound, func() error { return f.register(desk.Addr, "desk/none", terms) })
	f.Refused(pledgeway.ErrUnauthorized, func() error { return f.register(alice.Addr, appstest.Market, terms) })
	for name, change := range map[string]func(v *types.VenueTerms){
		"no commit phase":  func(v *types.VenueTerms) { v.CommitBlocks = 0 },
		"no reveal phase":  func(v *types.VenueTerms) { v.RevealBlocks = 0 },
		"too little time":  func(v *types.VenueTerms) { v.SettleBlocks = 1 },
		"too long":         func(v *types.VenueTerms) { v.RevealBlocks = 10_001 },
		"no version":       func(v *types.VenueTerms) { v.IntentVersion = 0 },
		"unknown type":     func(v *types.VenueTerms) { v.IntentType = "desk/none" },
		"type of a quote":  func(v *types.VenueTerms) { v.IntentType = appstest.QuoteType },
		"malformed type":   func(v *types.VenueTerms) { v.IntentType = "desk" },
		"oversized window": func(v *types.VenueTerms) { v.CommitBlocks = 1 << 63 },
	} {
		t.Run(name, func(t *testing.T) {
			bad := terms
			change(&bad)
			f.Refused(nil, func() error { return f.register(desk.Addr, appstest.Market, bad) })
		})
	}
	_, err := f.Submit(alice, f.Order(alice, appstest.Market, buy, 1, 50, 10_000))
	require.NoError(t, err)
	f.Refused(pledgeway.ErrState, func() error { return f.register(desk.Addr, appstest.Market, terms) })

	f.Refused(pledgeway.ErrUnauthorized, func() error {
		_, err := f.msg().UpdateParams(f.Ctx, &types.MsgUpdateParams{Authority: desk.Addr, Params: types.DefaultParams()})
		return err
	})
}

// TestSettlementPolicy pauses the market's batches in x/policy. The guard
// around the policy must not hide that.
func TestSettlementPolicy(t *testing.T) {
	f := newFixture(t)
	f.Rules(sealed)
	a, b := f.seal(alice, buy, 5, 100), f.seal(bob, sell, 5, 100)
	f.toReveal()
	f.reveal(a)
	f.reveal(b)
	f.toSettle()
	f.mustAdvance(1)
	f.Block()
	f.Pause(sealed, expected.ActionMarketSettle)
	f.Refused(pledgeway.ErrHeld, func() error { _, err := f.advance(1, 0); return err })
}
