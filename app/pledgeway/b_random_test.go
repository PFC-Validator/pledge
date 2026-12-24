package pledgeway_test

import (
	"bytes"
	"fmt"
	"math/rand"
	"slices"
	"testing"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	collateral "github.com/terra-money/core/v2/x/collateral/types"
	obligations "github.com/terra-money/core/v2/x/obligations/types"
	policy "github.com/terra-money/core/v2/x/policy/types"
	topics "github.com/terra-money/core/v2/x/topics/types"
)

// bSim is what the test believes about the chain. It is updated only from
// the rules in the specs, and every step compares it with the chain.
type bSim struct {
	t     *testing.T
	c     *Chain
	base  *R1
	rng   *rand.Rand
	step  int
	money map[string]int64 // expected holders of Denom by address

	invoices  []*bSimInvoice
	receipts  []*bSimSource
	transfers []*bSimSource
	sent      []bSimSent // successful messages, to be sent again

	paused, frozen bool
	escrowed       int64 // deposits less payments less withdrawals
	counts         map[string]int
}

type bSimSent struct {
	msg sdk.Msg
	res []byte
}

type bSimInvoice struct {
	*R1
	supplier                 string
	face, advance            int64
	state                    obligations.ObligationState
	revoked, reserved, open  bool // approval revoked; reservation active; intent open
	pending, done            []string
	collected, adjusted      int64
	signedFor                string // the approval the open intent names
	paid                     []int64
	open_                    map[uint64]*bSimSource // open exceptions, with the receipt when there is one
	attempts, reservationSeq int
	payments                 int
}

type bSimSource struct {
	id, to    string
	amount    int64
	used      int64
	by        map[*bSimInvoice]int64
	withdrawn bool
}

func (s *bSimSource) left() int64 { return s.amount - s.used }

func (v *bSimInvoice) complete() bool {
	return v.state == bFundedState && v.collected == v.face-v.adjusted && v.settled() && len(v.open_) == 0
}

// settled reports that no tier is owed anything. A tier can have been paid
// too much only because a receipt was withdrawn after the payment. That opens
// an exception of its own, so the resolver has to accept it.
func (v *bSimInvoice) settled() bool {
	for i, due := range v.due() {
		if v.paid[i] < due {
			return false
		}
	}
	return true
}

// due is the waterfall: a share of what was collected, a fixed part, and the
// rest, in order.
func (v *bSimInvoice) due() []int64 {
	left, out := v.collected, []int64{}
	for i, tier := range v.Terms.Waterfall {
		want := left
		if i < len(v.Terms.Waterfall)-1 {
			if tier.Bps > 0 {
				want = min(left, v.collected*int64(tier.Bps)/10_000)
			} else {
				want = min(left, tier.Fixed.Int64())
			}
		}
		out, left = append(out, want), left-want
	}
	return out
}

func (s *bSim) move(from, to string, amount int64) {
	f, t := s.addr(from), s.addr(to)
	if s.money[f] -= amount; s.money[f] == 0 {
		delete(s.money, f)
	}
	s.money[t] += amount
}

func (s *bSim) addr(who string) string {
	if who == bEscrow {
		return s.c.Escrow().String()
	}
	return s.c.Actor(who).String()
}

func (s *bSim) id(kind string) string { return fmt.Sprintf("%s-%d", kind, s.step) }

// send sends one message and checks whether it succeeds.
func (s *bSim) send(ok bool, msg sdk.Msg, why string) []byte {
	s.t.Helper()
	res, err := s.c.Tx(msg)
	if !ok {
		require.Error(s.t, err, "step %d: %s", s.step, why)
		return nil
	}
	require.NoError(s.t, err, "step %d: %s", s.step, why)
	s.counts[why]++
	return res[0]
}

func (s *bSim) remember(msg sdk.Msg, res []byte) { s.sent = append(s.sent, bSimSent{msg, res}) }

func (s *bSim) pick(ok func(*bSimInvoice) bool) *bSimInvoice {
	var from []*bSimInvoice
	for _, v := range s.invoices {
		if ok(v) {
			from = append(from, v)
		}
	}
	if len(from) == 0 {
		return nil
	}
	return from[s.rng.Intn(len(from))]
}

func (s *bSim) open() {
	n := len(s.invoices) + 1
	name, supplier := fmt.Sprintf("I%d", n), fmt.Sprintf("supplier-%d", n)
	face := 10_000 + s.rng.Int63n(90_000)
	advance := face * 9 / 10
	waterfall := s.rng.Intn(3)
	r := bInvoice(s.base, name, supplier, face, advance, func(terms *obligations.Terms) {
		zero := sdkmath.ZeroInt()
		switch waterfall {
		case 1:
			terms.Waterfall = []obligations.Tier{
				{Recipient: s.addr("operator"), Bps: uint32(1 + s.rng.Intn(500)), Fixed: zero, Label: "fee"},
				{Recipient: terms.Funder, Fixed: zero, Label: "funder"},
			}
		case 2:
			terms.Waterfall = []obligations.Tier{
				{Recipient: s.addr("operator"), Bps: uint32(1 + s.rng.Intn(200)), Fixed: zero, Label: "fee"},
				{Recipient: terms.Funder, Fixed: sdkmath.NewInt(advance + advance/50), Label: "funder"},
				{Recipient: terms.Supplier, Fixed: zero, Label: "residual"},
			}
		}
	})
	v := &bSimInvoice{R1: r, supplier: supplier, face: face, advance: advance, state: bApprovedState, open_: map[uint64]*bSimSource{}}
	v.paid = make([]int64, len(r.Terms.Waterfall))
	s.invoices = append(s.invoices, v)
	dep := bDepositMsg(s.c, "funder", s.id("dep"), r.Vault, advance)
	if res := s.send(!s.frozen, dep, "deposit"); res != nil {
		s.remember(dep, res)
		s.move("funder", bEscrow, advance)
		s.escrowed += advance
	}
}

func (s *bSim) available() int64 {
	free := s.escrowed
	for _, v := range s.invoices {
		if v.reserved {
			free -= v.advance
		}
	}
	return free
}

func (s *bSim) reserve() {
	v := s.pick(func(v *bSimInvoice) bool { return v.state == bApprovedState && !v.reserved && !v.revoked })
	if v == nil {
		return
	}
	v.reservationSeq++
	v.Reservation = fmt.Sprintf("fund/%s.%d", v.Obligation[6:], v.reservationSeq)
	s.sendReserve(v)
}

func (s *bSim) sendReserve(v *bSimInvoice) {
	if ok := s.available() >= v.advance && !s.paused; s.send(ok, bReserveMsg(v.R1, v.Reservation, v.advance), "reserve") != nil {
		v.reserved = true
	}
}

func (s *bSim) queue() {
	v := s.pick(func(v *bSimInvoice) bool { return v.state == bApprovedState && v.reserved && !v.revoked && !v.open })
	if v == nil {
		return
	}
	v.attempts++
	bSubmit(v.R1, fmt.Sprintf("n-%s-%d", v.Obligation[6:], v.attempts))
	v.open, v.signedFor = true, v.Approval
	for i := range 1 + s.rng.Intn(2) {
		id := fmt.Sprintf("pay-%s-%d-%d", v.Obligation[6:], v.attempts, i)
		bEnqueue(v.R1, id, fmt.Sprintf("f%d", i))
		v.pending = append(v.pending, id)
	}
}

func (s *bSim) execute() {
	v := s.pick(func(v *bSimInvoice) bool { return len(v.pending)+len(v.done) > 0 })
	if v == nil {
		return
	}
	i := s.rng.Intn(len(v.pending) + len(v.done))
	if i >= len(v.pending) { // redelivery
		cmd := v.R1.Execute(v.done[i-len(v.pending)])
		require.NotEqual(s.t, topics.CommandState_COMMAND_STATE_PENDING, cmd.State)
		s.counts["redelivered"]++
		return
	}
	id := v.pending[i]
	want := v.open && v.reserved && v.state == bApprovedState && v.signedFor == v.Approval && !s.paused && !s.frozen
	// A command queued for an earlier, cancelled intent can never pay.
	want = want && v.R1.Intent == bIntentOf(s.t, v.Command(id).Body)
	cmd := v.R1.Execute(id)
	require.Equal(s.t, want, cmd.State == topics.CommandState_COMMAND_STATE_SUCCEEDED, "step %d: %s: %v", s.step, id, cmd)
	if cmd.State != topics.CommandState_COMMAND_STATE_PENDING {
		v.pending = slices.Delete(v.pending, i, i+1)
		v.done = append(v.done, id)
	} else {
		s.counts["held"]++
	}
	if want {
		s.move(bEscrow, v.supplier, v.advance)
		s.escrowed -= v.advance
		v.state, v.open, v.reserved = bFundedState, false, false
		v.payments++
		s.counts["paid"]++
	}
}

func bIntentOf(t *testing.T, body []byte) string {
	require.Greater(t, len(body), 66)
	return string(body[2:66])
}

func (s *bSim) cancel() {
	v := s.pick(func(v *bSimInvoice) bool { return v.open || v.reserved })
	if v == nil {
		return
	}
	s.send(!v.open, bReleaseMsg(v.R1), "release") // refused under a live payment
	if v.open {
		s.send(true, bCancelIntent(v.R1), "cancel intent")
		v.open = false
		return
	}
	v.reserved = false
	s.send(false, bReleaseMsg(v.R1), "release twice")
	if s.rng.Intn(4) == 0 {
		s.send(true, &obligations.MsgCancelObligation{Signer: s.addr("funder"), Obligation: v.Obligation, Reason: "random"}, "cancel obligation")
		v.state = obligations.ObligationState_OBLIGATION_STATE_CANCELLED
	}
}

func (s *bSim) revokeApproval() {
	v := s.pick(func(v *bSimInvoice) bool { return !v.revoked && (v.state == bApprovedState || v.state == bFundedState) })
	if v == nil || s.rng.Intn(3) > 0 {
		return
	}
	s.send(true, bRevoke(s.c, "buyer", v.Approval), "revoke approval")
	v.revoked = true
	if v.state == bFundedState {
		s.opened(v, nil)
	} else {
		v.state = obligations.ObligationState_OBLIGATION_STATE_PROPOSED
	}
}

// approveAgain has the buyer sign the same terms again after a revocation.
// An intent that names the withdrawn approval must not pay.
func (s *bSim) approveAgain() {
	v := s.pick(func(v *bSimInvoice) bool { return v.state == obligations.ObligationState_OBLIGATION_STATE_PROPOSED })
	if v == nil {
		return
	}
	v.Approval = v.R1.Approve(v.Obligation, v.Terms, v.Commitment, s.id("again"))
	v.state, v.revoked = bApprovedState, false
	s.counts["approve again"]++
}

// opened finds the exception that has just been opened on an invoice.
func (s *bSim) opened(v *bSimInvoice, source *bSimSource) {
	all, _ := bExceptions(s.c, v.Obligation)
	require.NotEmpty(s.t, all, "step %d: no exception", s.step)
	last := all[len(all)-1]
	require.NotContains(s.t, v.open_, last.Id, "step %d: %s: %+v", s.step, v.Obligation, all)
	require.Equal(s.t, obligations.ExceptionState_EXCEPTION_STATE_OPEN, last.State)
	v.open_[last.Id] = source
}

// overpaid finds the exception for a tier that a reversal left overpaid. A
// second reversal may find the first one's exception still open.
func (s *bSim) overpaid(v *bSimInvoice) {
	all, _ := bExceptions(s.c, v.Obligation)
	for _, e := range all {
		if e.Kind == "overpaid" && e.State == obligations.ExceptionState_EXCEPTION_STATE_OPEN {
			v.open_[e.Id] = nil
			return
		}
	}
	require.Fail(s.t, "an overpaid tier without an exception", "step %d: %s", s.step, v.Obligation)
}

func (s *bSim) collect() {
	var src *bSimSource
	if len(s.receipts) > 0 && s.rng.Intn(3) == 0 {
		src = s.receipts[s.rng.Intn(len(s.receipts))]
	} else {
		amount := 1 + s.rng.Int63n(120_000)
		src = &bSimSource{id: bReceipt(s.base, s.id("bank"), amount), amount: amount, by: map[*bSimInvoice]int64{}}
		s.receipts = append(s.receipts, src)
	}
	var allocs []obligations.Allocation
	take := map[*bSimInvoice]int64{}
	left := src.left()
	for range 1 + s.rng.Intn(3) {
		v := s.pick(func(v *bSimInvoice) bool {
			return v.state == bFundedState && take[v] == 0 && src.by[v] == 0 && v.face-v.adjusted > v.collected
		})
		if v == nil || left == 0 {
			break
		}
		n := min(left, v.face-v.adjusted-v.collected)
		if s.rng.Intn(2) == 0 {
			n = 1 + s.rng.Int63n(n)
		}
		take[v] = n
		left -= n
		allocs = append(allocs, bAlloc(v.Obligation, n))
	}
	if len(allocs) == 0 {
		return
	}
	over := slices.Clone(allocs)
	over[0].Amount = over[0].Amount.AddRaw(left + 1)
	s.send(false, s.base.CollectMsg(s.id("over"), src.id, over...), "collect more than cleared")
	msg := s.base.CollectMsg(s.id("collect"), src.id, allocs...)
	res := s.send(!src.withdrawn, msg, "collect")
	if res == nil {
		return
	}
	s.remember(msg, res)
	for v, n := range take {
		v.collected += n
		src.used += n
		src.by[v] += n
	}
}

func (s *bSim) revokeReceipt() {
	if len(s.receipts) == 0 || s.rng.Intn(3) > 0 {
		return
	}
	src := s.receipts[s.rng.Intn(len(s.receipts))]
	for v := range src.by {
		if v.state != bFundedState {
			return
		}
	}
	if src.withdrawn {
		return
	}
	s.send(true, bRevoke(s.c, "servicer", src.id), "revoke receipt")
	src.withdrawn = true
	for v := range src.by {
		s.opened(v, src)
	}
}

func (s *bSim) resolve() {
	v := s.pick(func(v *bSimInvoice) bool { return len(v.open_) > 0 })
	if v == nil {
		return
	}
	var ids []uint64
	for id := range v.open_ {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	id := ids[s.rng.Intn(len(ids))]
	src := v.open_[id]
	msg := bResolve(s.c, "resolver", s.id("resolve"), id, src != nil)
	s.send(false, bResolve(s.c, "servicer", s.id("resolve"), id, src != nil), "resolve without authority")
	s.remember(msg, s.send(true, msg, "resolve"))
	s.send(false, bResolve(s.c, "resolver", s.id("resolve2"), id, src != nil), "resolve twice")
	delete(v.open_, id)
	if src != nil {
		v.collected -= src.by[v]
		due := v.due()
		for i := range due {
			if v.paid[i] > due[i] {
				s.overpaid(v)
				break
			}
		}
	}
}

func (s *bSim) dispute() {
	v := s.pick(func(v *bSimInvoice) bool {
		all, _ := bExceptions(s.c, v.Obligation)
		return v.state == bFundedState && !slices.ContainsFunc(all, func(e obligations.Exception) bool {
			return e.Kind == "dispute" && e.State == obligations.ExceptionState_EXCEPTION_STATE_OPEN // one at a time for a party
		})
	})
	if v == nil || s.rng.Intn(3) > 0 {
		return
	}
	s.send(true, &obligations.MsgDispute{Signer: s.addr(v.supplier), Obligation: v.Obligation, Reason: s.id("random")}, "dispute")
	s.opened(v, nil)
}

func (s *bSim) remit() {
	recipients := []string{"funder", "operator"}
	to := recipients[s.rng.Intn(2)]
	owed := func(v *bSimInvoice, to string) (tier int, left int64) {
		due := v.due()
		for i, tr := range v.Terms.Waterfall {
			if tr.Recipient == s.addr(to) && due[i] > v.paid[i] {
				return i, due[i] - v.paid[i]
			}
			if due[i] > v.paid[i] {
				break // earlier tiers come first
			}
		}
		return 0, 0
	}
	can := func(v *bSimInvoice) bool { _, n := owed(v, to); return v.state == bFundedState && n > 0 }
	first := s.pick(can)
	if first == nil {
		first = s.pick(func(v *bSimInvoice) bool { _, n := owed(v, v.supplier); return v.state == bFundedState && n > 0 })
		if first == nil {
			return
		}
		to = first.supplier
	}
	var src *bSimSource
	for _, old := range s.transfers {
		if old.to == to && old.left() > 0 && s.rng.Intn(2) == 0 {
			src = old
			break
		}
	}
	if src == nil {
		_, n := owed(first, to)
		amount := 1 + s.rng.Int63n(2*n)
		if s.rng.Intn(2) == 0 {
			amount = n
		}
		msg := bTransferMsg(s.c, "servicer", s.id("send"), to, amount)
		res := s.send(!s.frozen, msg, "transfer")
		if res == nil {
			return
		}
		s.remember(msg, res)
		var out obligations.MsgTransferResponse
		require.NoError(s.t, out.Unmarshal(res))
		s.move("servicer", to, amount)
		src = &bSimSource{id: out.TransferId, to: to, amount: amount}
		s.transfers = append(s.transfers, src)
		if s.rng.Intn(5) == 0 {
			return // the servicer dies before it records the remittance
		}
	}
	var allocs []obligations.Allocation
	take, tiers := map[*bSimInvoice]int64{}, map[*bSimInvoice]int{}
	left := src.left()
	for range 3 {
		v := first
		if len(allocs) > 0 {
			v = s.pick(func(v *bSimInvoice) bool { return can(v) && take[v] == 0 })
		}
		if v == nil || left == 0 {
			break
		}
		tier, n := owed(v, to)
		n = min(n, left)
		take[v], tiers[v], left = n, tier, left-n
		allocs = append(allocs, bTierAlloc(v.Obligation, uint32(tier), n))
	}
	over := slices.Clone(allocs)
	over[0].Amount = over[0].Amount.AddRaw(max(left+1, 1))
	s.send(false, bRemitMsg(s.c, s.id("over"), src.id, over...), "remit more than was sent")
	msg := bRemitMsg(s.c, s.id("remit"), src.id, allocs...)
	res := s.send(true, msg, "remit")
	s.remember(msg, res)
	var out obligations.MsgRecordRemittanceResponse
	require.NoError(s.t, out.Unmarshal(res))
	require.Equal(s.t, left, out.Unallocated.Int64())
	var closed []string
	for v, n := range take {
		v.paid[tiers[v]] += n
		src.used += n
		if v.complete() {
			v.state = bClosedState
			closed = append(closed, v.Obligation)
			s.counts["closed"]++
		}
	}
	slices.Sort(closed)
	got := slices.Clone(out.Closed)
	slices.Sort(got)
	require.Equal(s.t, closed, got, "step %d: closed", s.step)
}

func (s *bSim) writeOff() {
	v := s.pick(func(v *bSimInvoice) bool { return v.state == bFundedState && v.face-v.adjusted > v.collected })
	if v == nil || s.rng.Intn(4) > 0 {
		return
	}
	n := v.face - v.adjusted - v.collected
	s.send(false, bAdjust(s.c, "servicer", s.id("adj"), v.Obligation, "write_off", n), "write off without authority")
	msg := bAdjust(s.c, "resolver", s.id("adj"), v.Obligation, "write_off", n)
	s.remember(msg, s.send(true, msg, "write off"))
	v.adjusted += n
}

func (s *bSim) close() {
	v := s.pick(func(v *bSimInvoice) bool { return v.state == bFundedState })
	if v == nil {
		return
	}
	if bOb(s.c, v.Obligation).State == bClosedState && v.complete() {
		v.state = bClosedState // closed by the step that completed it
		return
	}
	if s.send(v.complete(), bClose(s.c, "servicer", v.Obligation), "close") != nil {
		v.state = bClosedState
	}
}

func (s *bSim) pause() {
	if !s.paused {
		s.send(true, bPause(s.c, "guardian", s.base.Vault, "*"), "pause")
		s.paused = true
		return
	}
	bRelax(s.c, s.base.Vault, policy.Relaxation{LiftPauses: []string{"*"}})
	s.paused = false
}

func (s *bSim) again() {
	if len(s.sent) == 0 {
		return
	}
	old := s.sent[s.rng.Intn(len(s.sent))]
	require.True(s.t, bytes.Equal(old.res, s.send(true, old.msg, "exact retry")), "step %d: a retry of %T got another answer", s.step, old.msg)
}

// check compares the whole chain with the model.
func (s *bSim) check(before bMoney) {
	now := bSnap(s.c)
	require.Equal(s.t, before.supply, now.supply, "step %d: supply", s.step)
	have := map[string]int64{}
	for k, n := range now.holders {
		if addr, ok := bytes.CutSuffix([]byte(k), []byte(" "+Denom)); ok {
			have[string(addr)] = n
		}
	}
	require.Equal(s.t, s.money, have, "step %d: balances", s.step)
	bSolvent(s.c, s.base.Vault, "fund/extra")
	var reserved int64
	for _, v := range s.invoices {
		o := bOb(s.c, v.Obligation)
		if o.State == bClosedState && v.complete() {
			v.state = bClosedState
		}
		require.Equal(s.t, v.state, o.State, "step %d: %s: %v", s.step, v.Obligation, bJournal(s.c, v.Obligation))
		require.Equal(s.t, v.collected, o.Collected.Int64(), "step %d: %s collected", s.step, v.Obligation)
		require.Equal(s.t, v.adjusted, o.Adjusted.Int64(), "step %d: %s adjusted", s.step, v.Obligation)
		require.EqualValues(s.t, len(v.open_), o.OpenExceptions, "step %d: %s exceptions", s.step, v.Obligation)
		due, paid := bTiers(s.c, v.Obligation)
		require.Equal(s.t, v.due(), due, "step %d: %s waterfall", s.step, v.Obligation)
		require.Equal(s.t, v.paid, paid, "step %d: %s paid", s.step, v.Obligation)
		require.LessOrEqual(s.t, v.payments, 1)
		if v.reserved {
			reserved += v.advance
		}
		if v.state == bClosedState {
			require.True(s.t, v.collected == v.face-v.adjusted && v.settled(), "step %d: %s closed with money missing", s.step, v.Obligation)
		}
	}
	require.Equal(s.t, [3]int64{s.escrowed - reserved, s.escrowed, reserved}, bLedger(s.c, s.base.Vault), "step %d: vault", s.step)
	for _, src := range append(slices.Clone(s.receipts), s.transfers...) {
		if src.used > 0 && !src.withdrawn {
			use := bUse(s.c, src.id)
			require.Equal(s.t, src.left(), use.Unallocated.Int64(), "step %d: %s", s.step, src.id)
		}
	}
}

func TestRandomInvoices(t *testing.T) {
	const steps = 600
	all := map[string]int{}
	for _, seed := range []int64{1, 2, 3, 4, 5} {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			c := New(t)
			base := Names(c)
			base.SetupNamespaces()
			base.SetupIssuers()
			base.SetupVault()
			base.SetupType()
			base.SetupTopic()
			bVault(base, "extra", 12_345, nil)
			s := &bSim{t: t, c: c, base: base, rng: rand.New(rand.NewSource(seed)), money: map[string]int64{}, escrowed: Advance, counts: map[string]int{}}
			for name, rich := range actors {
				if rich {
					s.money[s.addr(name)] = Wealth
				}
			}
			s.move("funder", bEscrow, Advance+12_345)
			start := bSnap(c)
			s.check(start)
			type op struct {
				weight int
				run    func()
			}
			ops := []op{
				{5, s.open}, {10, s.reserve}, {10, s.queue}, {14, s.execute}, {3, s.cancel}, {2, s.revokeApproval},
				{14, s.collect}, {3, s.revokeReceipt}, {5, s.resolve}, {2, s.dispute}, {3, s.approveAgain}, {18, s.remit}, {2, s.writeOff},
				{4, s.close}, {2, s.pause}, {8, s.again},
				{3, func() { s.frozen = !s.frozen; c.FreezeSends(Denom, s.frozen) }},
				{3, func() { c.NextBlock(1 + s.rng.Int63n(3)) }},
			}
			total := 0
			for _, o := range ops {
				total += o.weight
			}
			for range 4 {
				s.open()
				s.step++
			}
			for range steps {
				s.step++
				if s.step%200 == 0 {
					c.Restart()
				}
				n := s.rng.Intn(total)
				for _, o := range ops {
					if n -= o.weight; n < 0 {
						o.run()
						break
					}
				}
				if s.paused && s.rng.Intn(6) == 0 {
					s.pause()
				}
				if s.frozen && s.rng.Intn(4) == 0 {
					s.frozen = false
					c.FreezeSends(Denom, false)
				}
				s.check(start)
			}
			for _, v := range s.invoices {
				if v.reserved || v.payments > 0 {
					res := v.GetReservation(v.Reservation)
					require.Equal(t, v.payments == 1, res.State == collateral.ReservationState_RESERVATION_STATE_CONSUMED)
				}
			}
			for kind, n := range s.counts {
				all[kind] += n
			}
		})
	}
	t.Log(all)
	for _, kind := range []string{"paid", "closed", "held", "redelivered", "exact retry", "collect", "remit", "resolve", "dispute", "release",
		"cancel intent", "cancel obligation", "approve again", "revoke approval", "revoke receipt", "write off", "pause"} {
		require.NotZero(t, all[kind], "the runs never did: %s", kind)
	}
}
