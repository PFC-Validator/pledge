package keeper_test

import (
	"errors"
	"testing"

	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/collateral/types"
	intentstypes "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

const g1 = "acme/g1"

func newGuarantee(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	f.deposit(25_000)
	f.ok(f.msg.Reserve(f.ctx, f.guaranteeMsg(g1, 20_000)))
	require.EqualValues(t, 5_000, f.available())
	return f
}

// CL2: an open claim blocks release and expiry, and is paid once even after
// the deadline.
func TestGuarantee(t *testing.T) {
	f := newGuarantee(t)
	f.claim(g1, "c1", 12_000)
	f.claim(g1, "c1", 12_000) // an exact retry
	open := func(by, id string, amount int64) func() (any, error) {
		return func() (any, error) {
			return f.msg.OpenClaim(f.ctx, &types.MsgOpenClaim{Beneficiary: by, Reservation: g1, ClaimId: id, Amount: n(amount)})
		}
	}
	f.refused(pledgeway.ErrConflict, open(supplier, "c1", 1))
	f.refused(pledgeway.ErrInsufficient, open(supplier, "c2", 8_001))
	f.refused(pledgeway.ErrUnauthorized, open(stranger, "c2", 1))
	f.refused(sdkerrors.ErrInvalidRequest, open(supplier, "c2", 0))
	f.claim(g1, "c2", 8_000)

	release := func() (any, error) { return f.msg.Release(f.ctx, &types.MsgRelease{Owner: owner, Reservation: g1}) }
	expire := func() (any, error) { return f.msg.Expire(f.ctx, &types.MsgExpire{Signer: stranger, Reservation: g1}) }
	f.refused(pledgeway.ErrState, release)
	f.at(100)
	f.refused(pledgeway.ErrState, expire)
	f.refused(pledgeway.ErrState, release)
	f.refused(pledgeway.ErrExpired, open(supplier, "c3", 1))

	pay := f.intent(g1, "c1", 12_000)
	require.NoError(t, f.k.GuaranteeHandler().Open(f.ctx, pay))
	f.bank.fail = errors.New("the send failed")
	f.refused(nil, func() (any, error) {
		_, err := f.fill(pay)
		require.False(t, pledgeway.IsTerminal(err))
		return nil, err
	})
	f.bank.fail = nil
	effects, err := f.fill(pay)
	f.ok(effects, err)
	require.Len(t, effects, 1)
	require.Equal(t, "acme/g1/c1", effects[0].Id)
	require.EqualValues(t, 12_000, f.balance(supplier))
	require.Equal(t, "collateral/acme/g1/c1", f.policy.last.Operation)
	f.refused(pledgeway.ErrState, func() (any, error) {
		_, err := f.fill(pay)
		require.True(t, pledgeway.IsTerminal(err))
		return nil, err
	})

	closeClaim := func(by, id string) func() (any, error) {
		return func() (any, error) {
			return f.msg.CloseClaim(f.ctx, &types.MsgCloseClaim{Signer: by, Reservation: g1, ClaimId: id, Reason: "settled"})
		}
	}
	f.refused(pledgeway.ErrUnauthorized, closeClaim(stranger, "c2"))
	f.refused(pledgeway.ErrState, closeClaim(supplier, "c1"))
	f.refused(pledgeway.ErrNotFound, closeClaim(supplier, "c9"))
	f.ok(closeClaim(owner, "c2")())
	f.refused(pledgeway.ErrState, func() (any, error) { return f.fill(f.intent(g1, "c2", 8_000)) })
	c, err := f.query.Claims(f.ctx, &types.QueryClaimsRequest{Reservation: g1})
	require.NoError(t, err)
	require.Equal(t, types.ClaimState_CLAIM_STATE_PAID, c.Claims[0].State)
	require.Equal(t, types.ClaimState_CLAIM_STATE_REJECTED, c.Claims[1].State)

	f.ok(expire())
	require.EqualValues(t, 13_000, f.available())
}

func TestGuaranteeIntentTerms(t *testing.T) {
	f := newGuarantee(t)
	f.claim(g1, "c1", 100)
	f.ok(f.msg.Reserve(f.ctx, f.reserveMsg(r1, 100)))
	for name, change := range map[string]func(*intentstypes.Intent){
		"principal":       func(i *intentstypes.Intent) { i.Doc.Principal = stranger },
		"denom":           func(i *intentstypes.Intent) { i.Doc.Denom = "other" },
		"quantity":        func(i *intentstypes.Intent) { i.Doc.Quantity = n(99) },
		"payload":         func(i *intentstypes.Intent) { i.Doc.Payload = append(i.Doc.Payload, 0x20, 0x01) },
		"no payload":      func(i *intentstypes.Intent) { i.Doc.Payload = []byte{0xff} },
		"not a guarantee": func(i *intentstypes.Intent) { *i = f.intent(r1, "c1", 100) },
		"beneficiary": func(i *intentstypes.Intent) {
			i.Doc.Payload, _ = (&types.GuaranteePayload{Reservation: g1, ClaimId: "c1", Beneficiary: stranger}).Marshal()
		},
	} {
		t.Run(name, func(t *testing.T) {
			i := f.intent(g1, "c1", 100)
			change(&i)
			for _, do := range []func() (any, error){
				func() (any, error) { return nil, f.k.GuaranteeHandler().Open(f.ctx, i) },
				func() (any, error) { return f.fill(i) },
			} {
				f.refused(nil, func() (any, error) {
					_, err := do()
					require.True(t, pledgeway.IsTerminal(err), err)
					return nil, err
				})
			}
		})
	}
	f.refused(pledgeway.ErrNotFound, func() (any, error) {
		_, err := f.fill(f.intent(g1, "later", 100))
		require.False(t, pledgeway.IsTerminal(err), "the claim can still be opened")
		return nil, err
	})
	f.refused(pledgeway.ErrNotAllowed, func() (any, error) {
		return f.msg.OpenClaim(f.ctx, &types.MsgOpenClaim{Beneficiary: supplier, Reservation: r1, ClaimId: "c", Amount: n(1)})
	})
	require.NoError(t, f.k.GuaranteeHandler().Closed(f.ctx, f.intent(g1, "c1", 100)))
}

// Without partial payments a smaller claim could be opened but never paid.
func TestWholeGuarantee(t *testing.T) {
	f := newFixture(t)
	f.deposit(100)
	m := f.guaranteeMsg(g1, 100)
	m.AllowPartial = false
	f.ok(f.msg.Reserve(f.ctx, m))
	f.refused(pledgeway.ErrInsufficient, func() (any, error) {
		return f.msg.OpenClaim(f.ctx, &types.MsgOpenClaim{Beneficiary: supplier, Reservation: g1, ClaimId: "c", Amount: n(99)})
	})
	f.claim(g1, "c", 100)
	f.ok(f.fill(f.intent(g1, "c", 100)))
	require.Equal(t, types.ReservationState_RESERVATION_STATE_CONSUMED, f.reservation(g1).State)
}

func TestClaimLimit(t *testing.T) {
	f := newGuarantee(t)
	p := types.DefaultParams()
	p.MaxListLength = 3
	f.ok(f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: gov, Params: p}))
	for _, id := range []string{"a", "b", "c"} {
		f.claim(g1, id, 1)
	}
	d := &types.MsgOpenClaim{Beneficiary: supplier, Reservation: g1, ClaimId: "d", Amount: n(1)}
	f.refused(pledgeway.ErrLimit, func() (any, error) { return f.msg.OpenClaim(f.ctx, d) })
	f.ok(f.msg.CloseClaim(f.ctx, &types.MsgCloseClaim{Signer: supplier, Reservation: g1, ClaimId: "a"}))
	f.ok(f.msg.OpenClaim(f.ctx, d))
	f.refused(pledgeway.ErrLimit, func() (any, error) {
		return f.msg.CloseClaim(f.ctx, &types.MsgCloseClaim{Signer: supplier, Reservation: g1, ClaimId: "b", Reason: string(make([]byte, 257))})
	})
}

func TestReplaceMovesOpenClaims(t *testing.T) {
	f := newGuarantee(t)
	f.claim(g1, "paid", 1_000)
	f.ok(f.fill(f.intent(g1, "paid", 1_000)))
	f.claim(g1, "a", 6_000)
	f.claim(g1, "b", 4_000)
	m := types.MsgReplaceReservation{
		Owner: owner, Reservation: g1, NewId: "acme/g2", Beneficiary: supplier, Purpose: "g",
		Expires: pledgeway.Deadline{Height: 300}, Amount: n(10_000),
	}
	low, other := m, m
	low.Amount, other.Beneficiary = n(9_999), stranger
	f.refused(pledgeway.ErrInsufficient, func() (any, error) { return f.msg.ReplaceReservation(f.ctx, &low) })
	f.refused(pledgeway.ErrState, func() (any, error) { return f.msg.ReplaceReservation(f.ctx, &other) })
	stale := f.intent(g1, "a", 6_000)
	f.ok(f.msg.ReplaceReservation(f.ctx, &m))
	require.EqualValues(t, 14_000, f.available())
	f.refused(pledgeway.ErrState, func() (any, error) {
		_, err := f.fill(stale)
		require.True(t, pledgeway.IsTerminal(err))
		return nil, err
	})
	f.refused(pledgeway.ErrState, func() (any, error) {
		return f.msg.Release(f.ctx, &types.MsgRelease{Owner: owner, Reservation: "acme/g2"})
	})
	f.ok(f.fill(f.intent("acme/g2", "a", 6_000)))
	f.ok(f.fill(f.intent("acme/g2", "b", 4_000)))
	require.EqualValues(t, 11_000, f.balance(supplier))
	require.Equal(t, types.ReservationState_RESERVATION_STATE_CONSUMED, f.reservation("acme/g2").State)
	require.Equal(t, expected.HandlerGuarantee, f.reservation("acme/g2").Handler)
}
