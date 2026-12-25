package keeper_test

import (
	"fmt"
	"math/rand"
	"testing"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	attestation "github.com/terra-money/core/v2/x/attestation/types"
	intents "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/obligations"
	"github.com/terra-money/core/v2/x/obligations/types"
)

// ledger is what the test itself believes, kept without looking at the
// module's totals.
type ledger struct {
	cleared, adjusted, remitted map[string]int64
	posted                      map[string]map[string]int64 // receipt, obligation
	from                        map[string]int64            // transfer
}

// TestRandomRun sends thousands of valid and invalid requests in random
// order. After each one the exported state must validate, which replays every
// journal against the stored totals, and must agree with the test's own
// ledger and with the bank.
func TestRandomRun(t *testing.T) {
	seeds := 6
	if testing.Short() {
		seeds = 2
	}
	for seed := range seeds {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { randomRun(t, int64(seed), 900) })
	}
}

func randomRun(t *testing.T, seed int64, steps int) {
	r := rand.New(rand.NewSource(seed))
	f := newFixture(t)
	total := func() int64 {
		return f.has(vault) + f.has(servicer) + f.has(stranger) + f.has(supplier) + f.has(funder) + f.has(treasury) + f.has(pool)
	}
	supply := total()

	waterfalls := [][]types.Tier{
		{{Recipient: funder}},
		{{Recipient: treasury, Bps: 137}, {Recipient: funder, Fixed: sdkmath.NewInt(61)}, {Recipient: supplier, Bps: 3_333}, {Recipient: funder}},
		{{Recipient: treasury, Bps: 5_000}, {Recipient: funder, Bps: 4_999}, {Recipient: supplier}},
		{{Recipient: pool, Bps: 10}, {Recipient: funder}},
	}
	var ids []string
	paidOut := map[string]int64{}
	advances := map[string]int64{}
	for i := range 8 {
		id := fmt.Sprintf("ns/R%d", i)
		face := 1_000 + r.Int63n(2_000)
		advances[id] = 1 + r.Int63n(face)
		f.open(id, func(t *types.Terms) {
			t.Face, t.Advance, t.Waterfall = sdkmath.NewInt(face), sdkmath.NewInt(advances[id]), waterfalls[i%len(waterfalls)]
		})
		ids = append(ids, id)
		if i > 2 { // the rest are funded by the run, if at all
			f.approve(id)
			require.NoError(t, f.fill(f.intent(id)))
			paidOut[id]++
		}
	}
	l := ledger{map[string]int64{}, map[string]int64{}, map[string]int64{}, map[string]map[string]int64{}, map[string]int64{}}
	var receipts, transfers []string
	var live []intents.Intent
	var late []string            // invalid already, but the module has not been told
	totals := map[string]int64{} // what each receipt or transfer is for
	parent := map[string]string{}
	closings, kept := map[string]int{}, map[string][]types.JournalEntry{}
	accepted, refused := map[string]int{}, map[string]int{}

	pick := func(from []string) string { return from[r.Intn(len(from))] }
	receiptOf := func(id string) (string, bool) { // the receipt an exception is about
		_, ok := l.posted[id]
		return id, ok
	}
	for step := range steps {
		f.ctx = f.ctx.WithBlockHeight(f.ctx.BlockHeight() + 1)
		if step == steps/2 { // carry on from an export, as after an upgrade
			f = f.restart()
		}
		f.w.failSends, f.w.hold = r.Intn(6) == 0, r.Intn(10) == 0
		id := pick(ids)
		var name string
		var err error
		op := r.Intn(26)
		if op > 13 { // money mostly moves
			op = 3 + op%8
		}
		if len(late) > 0 && r.Intn(20) == 0 {
			f.invalidate(late[0], attestation.ReasonKeyCompromised)
			late = late[1:]
		}
	op:
		switch op {
		case 0:
			name = "approve"
			a := f.approval(id)
			err = f.tx(func(ctx sdk.Context) error {
				_, err := f.msgs.Approve(ctx, &types.MsgApprove{Signer: stranger, Obligation: id, AttestationId: a})
				return err
			})
		case 1:
			name = "open intent"
			i := f.intent(id)
			if err = f.tx(func(ctx sdk.Context) error { return f.k.FundHandler().Open(ctx, i) }); err == nil {
				live = append(live, i)
			}
		case 2:
			name = "fund"
			if len(live) == 0 {
				continue
			}
			i := live[r.Intn(len(live))]
			var p types.FundPayload
			require.NoError(t, p.Unmarshal(i.Doc.Payload))
			if err = f.fill(i); err == nil {
				paidOut[p.Obligation]++
			}
		case 3, 4:
			name = "receipt"
			amount := 1 + r.Int63n(900)
			receipts = append(receipts, f.receipt(amount))
			totals[receipts[len(receipts)-1]] = amount
		case 5, 6, 7:
			name = "collect"
			if len(receipts) == 0 {
				continue
			}
			rc := receipts[max(0, len(receipts)-1-r.Intn(5))]
			var a []types.Allocation
			for range 1 + r.Intn(3) {
				a = append(a, to(pick(ids[r.Intn(4):]), 1+r.Int63n(150)))
			}
			msg := &types.MsgRecordCollection{Servicer: servicer, OperationId: f.next("c"), AttestationId: rc, Allocations: a}
			send := func(ctx sdk.Context) error { _, err := f.msgs.RecordCollection(ctx, msg); return err }
			if err = f.tx(send); err == nil {
				require.NoError(t, f.tx(send), "an exact retry")
				for _, x := range a {
					l.cleared[x.Obligation] += x.Amount.Int64()
					if l.posted[rc] == nil {
						l.posted[rc] = map[string]int64{}
					}
					l.posted[rc][x.Obligation] += x.Amount.Int64()
				}
			}
		case 8:
			name = "transfer"
			msg := &types.MsgTransfer{Payer: servicer, OperationId: f.next("t"), Beneficiary: pick([]string{funder, funder, supplier, treasury, pool}), Amount: sdk.NewInt64Coin(denom, 1+r.Int63n(500))}
			var tid string
			send := func(ctx sdk.Context) error {
				res, err := f.msgs.Transfer(ctx, msg)
				if err == nil {
					tid = res.TransferId
				}
				return err
			}
			if err = f.tx(send); err == nil {
				require.NoError(t, f.tx(send), "an exact retry pays once")
				transfers, totals[tid] = append(transfers, tid), msg.Amount.Amount.Int64()
			}
		case 9, 10:
			name = "remit"
			if len(transfers) == 0 {
				continue
			}
			tid := pick(transfers)
			a := to(id, 1+r.Int63n(300))
			a.Tier = uint32(r.Intn(4))
			if r.Intn(4) > 0 { // often a payment to the right party
				tr, terr := f.k.Transfers.Get(f.ctx, tid)
				require.NoError(t, terr)
				for n, tier := range f.get(id).Terms.Waterfall {
					if tier.Recipient == tr.Beneficiary {
						a.Tier = uint32(n)
					}
				}
			}
			if o := f.get(id); r.Intn(4) > 0 && int(a.Tier) < len(o.Terms.Waterfall) { // often exactly what is owed
				res, qerr := f.query.Obligation(f.ctx, &types.QueryObligationRequest{Id: id})
				require.NoError(t, qerr)
				if owed := res.Tiers[a.Tier].Due.Sub(res.Tiers[a.Tier].Paid); owed.IsPositive() {
					a.Amount = sdkmath.MinInt(owed, sdkmath.NewInt(max(1, totals[tid]-l.from[tid])))
				}
			}
			if _, err = f.remit(tid, a); err == nil {
				l.remitted[id] += a.Amount.Int64()
				l.from[tid] += a.Amount.Int64()
			}
		case 11:
			name = "invalidate"
			if r.Intn(2) == 0 {
				continue
			}
			if r.Intn(6) == 0 {
				if a := f.get(id).Approval; a != "" {
					f.invalidate(a, attestation.ReasonRevoked)
				}
				break
			}
			if len(receipts) == 0 {
				continue
			}
			rc := pick(receipts)
			if f.w.invalid[rc] != "" {
				continue
			}
			switch r.Intn(4) {
			case 0:
				f.invalidate(rc, attestation.ReasonRevoked)
				break op
			case 1:
				f.w.invalid[rc] = attestation.ReasonKeyCompromised
				late = append(late, rc)
				break op
			}
			amount := 1 + r.Int63n(900)
			next := f.correction(amount, rc)
			receipts, totals[next], parent[next] = append(receipts, next), amount, rc
		case 12:
			name = "resolve"
			open := []types.Exception{}
			for _, e := range f.exceptions(id) {
				if e.State == types.ExceptionState_EXCEPTION_STATE_OPEN {
					open = append(open, e)
				}
			}
			if len(open) == 0 && r.Intn(4) > 0 {
				continue
			}
			if len(open) == 0 {
				name = "dispute"
				err = f.tx(func(ctx sdk.Context) error {
					_, err := f.msgs.Dispute(ctx, &types.MsgDispute{Signer: pick([]string{supplier, funder, servicer, stranger}), Obligation: id, Reason: pick([]string{"a", "b"})})
					return err
				})
				break
			}
			e, reverse := open[r.Intn(len(open))], r.Intn(3) > 0
			if err = f.resolve(e.Id, reverse); err == nil && reverse {
				rc, ok := receiptOf(e.Reference)
				require.True(t, ok)
				l.cleared[id] -= l.posted[rc][id]
				l.posted[rc][id] = 0
			}
		case 13:
			name = "adjust or close"
			o := f.get(id)
			left := o.FaceToCollect().Sub(o.Cleared).Int64()
			amount := r.Int63n(120) - 60
			finish := left >= 0 && r.Intn(2) == 0
			if finish || left > 0 && left < 300 {
				amount = left
			}
			if err = f.tx(func(ctx sdk.Context) error {
				_, err := f.msgs.Adjust(ctx, &types.MsgAdjust{Resolver: resolver, OperationId: f.next("a"), Obligation: id, Amount: sdkmath.NewInt(amount), Kind: types.AdjustCharge, Reason: "x"})
				return err
			}); err == nil {
				l.adjusted[id] += amount
			}
			if finish { // pay what is owed, so that nothing but its evidence can keep it open
				res, qerr := f.query.Obligation(f.ctx, &types.QueryObligationRequest{Id: id})
				require.NoError(t, qerr)
				for _, tier := range res.Tiers {
					owed := tier.Due.Sub(tier.Paid).Int64()
					if f.w.failSends || owed <= 0 || o.State != types.ObligationState_OBLIGATION_STATE_FUNDED {
						continue
					}
					tid, a := f.send(tier.Recipient, owed), to(id, owed)
					a.Tier = tier.Tier
					_, rerr := f.remit(tid, a)
					require.NoError(t, rerr)
					transfers, totals[tid], l.from[tid] = append(transfers, tid), owed, owed
					l.remitted[id] += owed
				}
			}
			_ = f.tx(func(ctx sdk.Context) error {
				_, err := f.msgs.Close(ctx, &types.MsgClose{Signer: servicer, Obligation: id})
				return err
			})
		}
		if err == nil {
			accepted[name]++
		} else {
			refused[name]++
		}

		g := f.check()
		require.Equal(t, supply, total(), "coins appeared or vanished")
		reported := map[[2]string]int{}
		for _, e := range g.Exceptions {
			if attestation.IsAttestationID(e.Reference) {
				reported[[2]string{e.Obligation, e.Reference}]++
				require.Equal(t, 1, reported[[2]string{e.Obligation, e.Reference}], "reported twice")
			}
		}
		advanced, sent := int64(0), int64(0)
		for _, o := range g.Obligations {
			require.Equal(t, l.cleared[o.Id], o.Cleared.Int64())
			require.Equal(t, l.cleared[o.Id], o.Collected.Int64())
			require.Equal(t, l.adjusted[o.Id], o.Adjusted.Int64())
			require.Equal(t, l.remitted[o.Id], o.Remitted.Int64())
			require.LessOrEqual(t, paidOut[o.Id], int64(1), "funded more than once")
			advanced += paidOut[o.Id] * advances[o.Id]
			due := sdkmath.ZeroInt()
			for _, d := range types.Due(o.Terms.Waterfall, o.Collected) {
				due = due.Add(d)
			}
			require.True(t, due.Equal(o.Collected))

			now := f.journal(o.Id)
			old := kept[o.Id]
			require.GreaterOrEqual(t, len(now), len(old))
			for i := range old {
				require.Equal(t, old[i], now[i], "an entry changed")
			}
			for _, e := range now[len(old):] {
				if e.Kind == types.EntryKind_ENTRY_KIND_CLOSED {
					closings[o.Id]++
					for rc, posted := range l.posted {
						if posted[o.Id] > 0 && f.w.invalid[rc] != "" {
							require.Equal(t, 1, reported[[2]string{o.Id, rc}], "closed on an invalid receipt")
						}
					}
				}
			}
			kept[o.Id] = now
		}
		for _, tr := range g.Transfers {
			sent += tr.Amount.Amount.Int64()
			require.LessOrEqual(t, l.from[tr.Id], totals[tr.Id])
		}
		require.Equal(t, int64(10_000_000)-advanced, f.has(vault))
		require.Equal(t, int64(10_000_000)-sent, f.has(servicer))
		for _, rc := range receipts { // a receipt and what it corrects are one sum of money
			used := int64(0)
			for at := rc; at != ""; at = parent[at] {
				for _, amount := range l.posted[at] {
					used += amount
				}
			}
			if f.w.invalid[rc] == "" && len(l.posted[rc]) > 0 {
				require.LessOrEqual(t, used, totals[rc])
			}
		}
	}
	for _, id := range ids {
		if paidOut[id] > 0 {
			f.settle(id)
		}
	}
	f.check()
	require.Equal(t, supply, total())
	t.Logf("accepted %v, refused %v, closings %v", accepted, refused, closings)
}

// settle finishes a funded obligation from whatever state the run left it in:
// no mix of failures may leave a claim that cannot be closed.
func (f *fixture) settle(id string) {
	f.w.failSends = false
	for range 3 { // a reversal can open one more exception
		for _, e := range f.exceptions(id) {
			if e.State == types.ExceptionState_EXCEPTION_STATE_OPEN && f.resolve(e.Id, true) != nil {
				require.NoError(f.t, f.resolve(e.Id, false))
			}
		}
	}
	o := f.get(id)
	if left := o.FaceToCollect().Sub(o.Cleared); left.IsPositive() {
		require.NoError(f.t, f.collect(f.receipt(left.Int64()), to(id, left.Int64())))
	}
	res, err := f.query.Obligation(f.ctx, &types.QueryObligationRequest{Id: id})
	require.NoError(f.t, err)
	for _, tier := range res.Tiers {
		if owed := tier.Due.Sub(tier.Paid); owed.IsPositive() {
			a := to(id, owed.Int64())
			a.Tier = tier.Tier
			_, err := f.remit(f.send(tier.Recipient, owed.Int64()), a)
			require.NoError(f.t, err)
		}
	}
	if f.get(id).OpenExceptions == 0 && f.get(id).State != closed { // an adjustment did the last of it
		_, err := f.close(id)
		require.NoError(f.t, err)
	}
	for _, e := range f.exceptions(id) { // about receipts the module had not been told of
		if e.State == types.ExceptionState_EXCEPTION_STATE_OPEN {
			require.NoError(f.t, f.resolve(e.Id, false))
		}
	}
	requireState(f.t, f, id, closed)
}

// restart moves the module's state to a new store through its JSON genesis.
func (f *fixture) restart() *fixture {
	next := bareFixture(f.t)
	g := f.check()
	cdc := codecFor()
	raw := cdc.MustMarshalJSON(g)
	next.ctx = next.ctx.WithBlockHeight(f.ctx.BlockHeight()).WithBlockTime(f.ctx.BlockTime())
	obligations.NewAppModule(next.k).InitGenesis(next.ctx, cdc, raw)
	require.Equal(f.t, string(raw), string(obligations.NewAppModule(next.k).ExportGenesis(next.ctx, cdc)))
	it, err := f.w.balances.Iterate(f.ctx, nil)
	require.NoError(f.t, err)
	balances, err := it.KeyValues()
	require.NoError(f.t, err)
	for _, b := range balances {
		require.NoError(f.t, next.w.balances.Set(next.ctx, b.Key, b.Value))
	}
	rit, err := f.w.reservations.Iterate(f.ctx, nil)
	require.NoError(f.t, err)
	reservations, err := rit.Values()
	require.NoError(f.t, err)
	for _, x := range reservations {
		require.NoError(f.t, next.w.reservations.Set(next.ctx, x.Id, x))
	}
	next.w.records, next.w.invalid, next.n = f.w.records, f.w.invalid, f.n
	return next
}
