package keeper_test

import (
	"errors"
	"fmt"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

func (f *fixture) try(executor account, id, fillID string, quantity int64) func() error {
	return func() error { _, err := f.fill(executor, id, fillID, quantity); return err }
}

func (f *fixture) cancel(by account, id string) error {
	_, err := f.msg.CancelIntent(f.ctx, &types.MsgCancelIntent{Principal: by.addr, IntentId: id})
	return err
}

func (f *fixture) expire(id string) error {
	_, err := f.msg.ExpireIntent(f.ctx, &types.MsgExpireIntent{Signer: f.stranger.addr, IntentId: id})
	return err
}

func TestExactFillPaysOnce(t *testing.T) {
	f := newFixture(t)
	id := f.submit(f.doc(fundType, 95_000))
	f.refuses(sdkerrors.ErrInvalidRequest, true, f.try(f.servicer, id, "short", 94_999))
	f.refuses(sdkerrors.ErrInvalidRequest, true, f.try(f.servicer, id, "over", 95_001))

	first, err := f.fill(f.servicer, id, "pay", 95_000)
	require.NoError(t, err)
	require.False(t, first.Existing)
	require.Equal(t, []pledgeway.EffectRef{pledgeway.NewEffect(f.ctx, "bank", "transfer", id+".pay")}, first.Fill.Effects)
	require.Equal(t, expected.FillRequest{FillID: "pay", Executor: f.servicer.addr, Quantity: sdkmath.NewInt(95_000)}, f.fund.last)

	i := f.intent(id)
	require.Equal(t, types.IntentState_INTENT_STATE_FILLED, i.State)
	require.True(t, i.Remaining.IsZero())
	require.Equal(t, int64(10), i.ClosedHeight)

	f.ctx = f.ctx.WithBlockHeight(5_000)
	again, err := f.fill(f.servicer, id, "pay", 95_000)
	require.NoError(t, err)
	require.True(t, again.Existing)
	require.Equal(t, first.Fill, again.Fill)

	f.refuses(pledgeway.ErrConflict, true, f.try(f.servicer, id, "pay", 1))
	f.refuses(pledgeway.ErrConflict, false, f.try(f.stranger, id, "pay", 95_000))
	f.refuses(pledgeway.ErrState, true, f.try(f.servicer, id, "again", 95_000))
	f.refuses(pledgeway.ErrState, false, func() error { return f.cancel(f.funder, id) })
	f.refuses(pledgeway.ErrState, false, func() error { return f.expire(id) })

	require.Equal(t, int64(95_000), f.credit())
	require.Equal(t, int64(1), f.closedCalls(id))
	require.Equal(t, 1, f.count(types.EventFilled))
	require.Equal(t, 1, f.count(types.EventClosed))
	require.Equal(t, 1, f.count("paid"))
}

func TestFailedFillLeavesEverything(t *testing.T) {
	f := newFixture(t)
	id := f.submit(f.doc(fundType, 95_000))
	f.fund.fail = errBank
	f.refuses(errBank, false, f.try(f.servicer, id, "pay", 95_000))
	f.fund.fail = pledgeway.Terminal(errBank)
	f.refuses(errBank, true, f.try(f.servicer, id, "pay", 95_000))
	f.fund.fail, f.fund.failClosed = nil, errBank
	f.refuses(errBank, false, f.try(f.servicer, id, "pay", 95_000))
	f.refuses(errBank, false, func() error { return f.cancel(f.funder, id) })

	f.fund.failClosed = nil
	_, err := f.fill(f.servicer, id, "pay", 95_000)
	require.NoError(t, err)
	require.Equal(t, int64(95_000), f.credit())
	require.Equal(t, int64(1), f.closedCalls(id))
}

func TestPartialFills(t *testing.T) {
	f := newFixture(t)
	d := f.doc(partType, 100)
	id := f.submit(d)
	_, err := f.fill(f.servicer, id, "a", 60)
	require.NoError(t, err)
	require.Equal(t, types.IntentState_INTENT_STATE_PARTIALLY_FILLED, f.intent(id).State)
	require.Zero(t, f.closedCalls(id))
	f.refuses(pledgeway.ErrInsufficient, true, f.try(f.servicer, id, "b", 41))
	_, err = f.fill(f.stranger, id, "b", 40)
	require.NoError(t, err)
	require.Equal(t, types.IntentState_INTENT_STATE_FILLED, f.intent(id).State)
	require.Equal(t, int64(100), f.credit())
	require.Equal(t, int64(1), f.closedCalls(id))
}

func TestCancelKeepsCommittedFills(t *testing.T) {
	f := newFixture(t)
	id := f.submit(f.doc(partType, 100))
	_, err := f.fill(f.servicer, id, "a", 60)
	require.NoError(t, err)
	f.refuses(pledgeway.ErrUnauthorized, false, func() error { return f.cancel(f.servicer, id) })

	res, err := f.msg.CancelIntent(f.ctx, &types.MsgCancelIntent{Principal: f.funder.addr, IntentId: id})
	require.NoError(t, err)
	require.Equal(t, int64(40), res.Released.Int64())
	require.Equal(t, int64(1), f.closedCalls(id))
	f.refuses(pledgeway.ErrState, false, func() error { return f.cancel(f.funder, id) })
	f.refuses(pledgeway.ErrState, true, f.try(f.servicer, id, "b", 40))

	again, err := f.fill(f.servicer, id, "a", 60)
	require.NoError(t, err)
	require.True(t, again.Existing)
	require.Equal(t, int64(60), f.credit())
}

func TestDeadline(t *testing.T) {
	f := newFixture(t)
	byTime := f.doc(partType, 100)
	byTime.Deadline = pledgeway.Deadline{UnixTime: 2_000}
	timed, high := f.submit(byTime), f.submit(f.doc(fundType, 100))
	_, err := f.fill(f.servicer, timed, "a", 60)
	require.NoError(t, err)
	f.refuses(pledgeway.ErrState, false, func() error { return f.expire(timed) })

	f.ctx = f.ctx.WithBlockTime(time.Unix(2_000, 0)).WithBlockHeight(100)
	// Nobody has expired either of them yet.
	f.refuses(pledgeway.ErrExpired, true, f.try(f.servicer, timed, "b", 40))
	f.refuses(pledgeway.ErrExpired, true, f.try(f.servicer, high, "b", 100))
	for _, id := range []string{timed, high} {
		require.NoError(t, f.expire(id))
		require.Equal(t, types.IntentState_INTENT_STATE_EXPIRED, f.intent(id).State)
		require.Equal(t, int64(1), f.closedCalls(id))
		f.refuses(pledgeway.ErrState, false, func() error { return f.expire(id) })
		f.refuses(pledgeway.ErrExpired, true, f.try(f.servicer, id, "b", 40))
	}
	again, err := f.fill(f.servicer, timed, "a", 60)
	require.NoError(t, err)
	require.True(t, again.Existing)
}

func TestExecutorsAndStart(t *testing.T) {
	f := newFixture(t)
	d := f.doc(fundType, 100)
	d.Executors, d.NotBeforeUnixTime = []string{f.servicer.addr}, 1_500
	id := f.submit(d)
	f.refuses(pledgeway.ErrUnauthorized, false, f.try(f.stranger, id, "a", 100))
	f.refuses(pledgeway.ErrState, false, f.try(f.servicer, id, "a", 100))
	f.ctx = f.ctx.WithBlockTime(time.Unix(1_500, 0))
	_, err := f.fill(f.servicer, id, "a", 100)
	require.NoError(t, err)
}

func TestFillShape(t *testing.T) {
	f := newFixture(t)
	id := f.submit(f.doc(partType, 100))
	f.refuses(sdkerrors.ErrInvalidRequest, true, f.try(f.servicer, id, "a", 0))
	f.refuses(sdkerrors.ErrInvalidRequest, true, f.try(f.servicer, id, "a", -5))
	f.refuses(sdkerrors.ErrInvalidRequest, true, f.try(f.servicer, id, "a/b", 5))
	f.refuses(sdkerrors.ErrInvalidRequest, true, f.try(f.servicer, "XYZ", "a", 5))
	f.refuses(sdkerrors.ErrInvalidRequest, true, func() error {
		_, err := f.msg.Fill(f.ctx, &types.MsgFill{Executor: f.servicer.addr, IntentId: id, FillId: "a"})
		return err
	})
	// The intent may still be submitted, so a queue has to keep trying.
	f.refuses(pledgeway.ErrNotFound, false, f.try(f.servicer, pledgeway.HashHex([]byte("later")), "a", 5))
}

func TestFillOnAnotherChain(t *testing.T) {
	f := newFixture(t)
	id := f.submit(f.doc(fundType, 100))
	f.ctx = f.ctx.WithChainID("Pledgeway-2")
	f.refuses(pledgeway.ErrNotAllowed, true, f.try(f.servicer, id, "a", 100))
}

func TestHandlerCannotReenter(t *testing.T) {
	f := newFixture(t)
	other := f.submit(f.doc(partType, 10))
	id := f.submit(f.doc(partType, 100))
	deep := false
	f.fund.during = func(ctx sdk.Context, i types.Intent) error {
		if i.Id == other {
			// Through a second intent, the first is still being handled.
			_, _, err := f.k.Fill(ctx, f.servicer.addr, types.FillCommand{IntentId: id, FillId: "nested", Quantity: sdkmath.OneInt()})
			require.ErrorIs(t, err, pledgeway.ErrState)
			deep = true
			return nil
		}
		// The stored intent already shows the quantity as used.
		stored, err := f.k.GetIntent(ctx, id)
		require.NoError(t, err)
		require.Equal(t, int64(40), stored.Remaining.Int64())
		require.Equal(t, int64(100), i.Remaining.Int64())
		for _, fillID := range []string{"a", "b"} {
			_, _, err = f.k.Fill(ctx, f.servicer.addr, types.FillCommand{IntentId: id, FillId: fillID, Quantity: sdkmath.NewInt(40)})
			require.ErrorIs(t, err, pledgeway.ErrState)
		}
		_, err = f.k.Cancel(ctx, f.funder.addr, id)
		require.ErrorIs(t, err, pledgeway.ErrState)
		_, _, err = f.k.Fill(ctx, f.servicer.addr, types.FillCommand{IntentId: other, FillId: "x", Quantity: sdkmath.OneInt()})
		return err
	}
	_, err := f.fill(f.servicer, id, "a", 60)
	require.NoError(t, err)
	require.True(t, deep)
	require.Equal(t, int64(61), f.credit())
	require.Equal(t, int64(40), f.intent(id).Remaining.Int64())
}

func TestSecondNamespace(t *testing.T) {
	f := newFixture(t)
	fund, claim := f.doc(fundType, 100), f.doc(claimType, 100)
	// The advance's signature does not cover the same terms as a claim.
	crossed := f.sign(f.funder, f.servicer.addr, fund)
	crossed.Doc.Type, crossed.Doc.SchemaHash = claim.Type, claim.SchemaHash
	f.refuses(pledgeway.ErrUnauthorized, false, func() error { _, err := f.msg.SubmitIntent(f.ctx, crossed); return err })

	cancelled, paid := f.submit(claim), f.submit(f.doc(claimType, 70))
	require.NoError(t, f.cancel(f.funder, cancelled))
	f.refuses(pledgeway.ErrState, true, f.try(f.servicer, cancelled, "c", 100))
	res, err := f.fill(f.servicer, paid, "c", 70)
	require.NoError(t, err)
	require.Equal(t, "guarantee", res.Fill.Effects[0].Module)
	require.Zero(t, f.credit())
	require.Equal(t, int64(100), f.books.get(f.ctx, "released/"+cancelled).Int64())
	require.Equal(t, int64(70), f.books.get(f.ctx, "claim/"+f.intent(paid).Doc.Nonce).Int64())
}

func TestCommandHandler(t *testing.T) {
	f := newFixture(t)
	h := f.k.CommandHandler()
	id := f.submit(f.doc(fundType, 95_000))
	body, err := (&types.FillCommand{IntentId: id, FillId: "pay", Quantity: sdkmath.NewInt(95_000)}).Marshal()
	require.NoError(t, err)
	require.NoError(t, h.Validate(f.ctx, 1, body))
	run := func(executor account, body []byte) ([]pledgeway.EffectRef, error) {
		return h.Handle(f.ctx, expected.CommandRequest{Topic: "receivables/t", CommandID: "c", Executor: executor.addr, Version: 1, Body: body})
	}

	unknown := append(append([]byte(nil), body...), varintField(9, 1)...)
	padded := join(bytesField(1, []byte(id)), bytesField(2, []byte("pay")), bytesField(3, []byte("095000")))
	zero, err := (&types.FillCommand{IntentId: id, FillId: "pay", Quantity: sdkmath.ZeroInt()}).Marshal()
	require.NoError(t, err)
	for _, bad := range [][]byte{nil, {0xff}, unknown, padded, zero} {
		require.ErrorIs(t, h.Validate(f.ctx, 1, bad), sdkerrors.ErrInvalidRequest)
		f.refuses(sdkerrors.ErrInvalidRequest, true, func() error { _, err := run(f.servicer, bad); return err })
	}

	f.fund.fail = errBank
	f.refuses(errBank, false, func() error { _, err := run(f.servicer, body); return err })
	f.fund.fail = nil
	first, err := run(f.servicer, body)
	require.NoError(t, err)
	require.Len(t, first, 1)
	require.Equal(t, f.servicer.addr, f.fund.last.Executor)

	f.ctx = f.ctx.WithBlockHeight(5_000)
	for _, executor := range []account{f.servicer, f.stranger} {
		again, err := run(executor, body)
		require.NoError(t, err)
		require.Equal(t, first, again)
	}
	conflicting, err := (&types.FillCommand{IntentId: id, FillId: "pay", Quantity: sdkmath.OneInt()}).Marshal()
	require.NoError(t, err)
	f.refuses(pledgeway.ErrConflict, true, func() error { _, err := run(f.servicer, conflicting); return err })
	other, err := (&types.FillCommand{IntentId: id, FillId: "pay2", Quantity: sdkmath.NewInt(95_000)}).Marshal()
	require.NoError(t, err)
	f.refuses(pledgeway.ErrState, true, func() error { _, err := run(f.servicer, other); return err })
	require.Equal(t, int64(95_000), f.credit())
}

func TestRegisterHandlerRefusesMistakes(t *testing.T) {
	f := newFixture(t)
	require.Panics(t, func() { f.k.RegisterHandler(expected.HandlerFund, f.fund) })
	require.Panics(t, func() { f.k.RegisterHandler("", f.fund) })
	require.Panics(t, func() { f.k.RegisterHandler("x", nil) })
}

func TestUpdateParams(t *testing.T) {
	f := newFixture(t)
	p := types.DefaultParams()
	p.MaxPayloadBytes = 1
	update := func(by string, p types.Params) func() error {
		return func() error {
			_, err := f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: by, Params: p})
			return err
		}
	}
	f.refuses(pledgeway.ErrUnauthorized, false, update(f.funder.addr, p))
	f.refuses(sdkerrors.ErrInvalidRequest, false, update(authority, types.Params{}))
	id := f.submit(f.doc(fundType, 5))
	require.NoError(t, update(authority, p)())
	d := f.doc(fundType, 5)
	f.refuses(pledgeway.ErrLimit, false, func() error {
		_, err := f.msg.SubmitIntent(f.ctx, f.sign(f.funder, f.servicer.addr, d))
		return err
	})
	// What was accepted under the old limits still fills and imports.
	_, err := f.fill(f.servicer, id, "a", 5)
	require.NoError(t, err)
	g, err := f.k.ExportGenesis(f.ctx)
	require.NoError(t, err)
	require.NoError(t, g.Validate())
}

func TestQueries(t *testing.T) {
	f := newFixture(t)
	p := types.DefaultParams()
	p.MaxPageSize = 2
	_, err := f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: authority, Params: p})
	require.NoError(t, err)

	all, err := f.query.Types(f.ctx, &types.QueryTypesRequest{})
	require.NoError(t, err)
	require.Len(t, all.Types, 2)
	require.NotEmpty(t, all.Pagination.NextKey)
	mine, err := f.query.Types(f.ctx, &types.QueryTypesRequest{Namespace: "guarantees"})
	require.NoError(t, err)
	require.Len(t, mine.Types, 1)
	require.Equal(t, claimType, mine.Types[0].Name)
	none, err := f.query.Types(f.ctx, &types.QueryTypesRequest{Namespace: "guarantee"})
	require.NoError(t, err)
	require.Empty(t, none.Types)

	id := f.submit(f.doc(partType, 100))
	f.submit(f.doc(partType, 100))
	f.submit(f.doc(partType, 100))
	for n := 0; n < 5; n++ {
		_, err := f.fill(f.servicer, id, fmt.Sprintf("f%d", n), 1)
		require.NoError(t, err)
	}
	var fills []types.Fill
	page := &types.QueryIntentRequest{Id: id}
	for {
		res, err := f.query.Intent(f.ctx, page)
		require.NoError(t, err)
		require.LessOrEqual(t, len(res.Fills), 2)
		fills = append(fills, res.Fills...)
		if len(res.Pagination.NextKey) == 0 {
			break
		}
		page.Pagination = pageKey(res.Pagination.NextKey)
	}
	require.Len(t, fills, 5)

	first, err := f.query.IntentsByPrincipal(f.ctx, &types.QueryIntentsByPrincipalRequest{Principal: f.funder.addr})
	require.NoError(t, err)
	require.Len(t, first.Intents, 2)
	rest, err := f.query.IntentsByPrincipal(f.ctx, &types.QueryIntentsByPrincipalRequest{
		Principal: f.funder.addr, Pagination: pageKey(first.Pagination.NextKey),
	})
	require.NoError(t, err)
	require.Len(t, rest.Intents, 1)

	one, err := f.query.Fill(f.ctx, &types.QueryFillRequest{IntentId: id, FillId: "f3"})
	require.NoError(t, err)
	require.Equal(t, fills[3], one.Fill)
	_, err = f.query.Fill(f.ctx, &types.QueryFillRequest{IntentId: id, FillId: "f9"})
	require.Error(t, err)
	_, err = f.query.Type(f.ctx, &types.QueryTypeRequest{Name: fundType, Version: 3})
	require.Error(t, err)
	require.False(t, errors.Is(err, pledgeway.ErrNotFound), "a query answers with a gRPC status")
}
