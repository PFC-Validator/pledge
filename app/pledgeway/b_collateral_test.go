package pledgeway_test

import (
	"bytes"
	"testing"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/stretchr/testify/require"

	collateral "github.com/terra-money/core/v2/x/collateral/types"
	obligations "github.com/terra-money/core/v2/x/obligations/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	policy "github.com/terra-money/core/v2/x/policy/types"
)

// CL1 and B02: deposit and reserve 95,000, leave nothing for a competing
// draw, release once.
func TestCL1_BankBackedReservation(t *testing.T) {
	c := New(t)
	r := Names(c)
	r.SetupNamespaces()
	start := bSnap(c)
	r.SetupVault()
	bMoved(c, start, map[string]int64{"funder": -Advance, bEscrow: Advance})
	require.Equal(t, [3]int64{Advance, Advance, 0}, r.GetAvailable())

	c.Fork(t, "deposits", func(t *testing.T, c *Chain) {
		r, before := r.With(c), bSnap(c)
		r.Deposit("deposit-1", Advance) // an exact retry
		bUnmoved(c, before)
		require.Equal(t, [3]int64{Advance, Advance, 0}, r.GetAvailable())
		bRefused(c, bDepositMsg(c, "funder", "deposit-1", r.Vault, 1), pledgeway.ErrConflict)
		bRefused(c, bDepositMsg(c, "mallory", "d", r.Vault, 1), pledgeway.ErrUnauthorized)
		bRefused(c, bDepositMsg(c, "funder", "d", r.Vault, 2*Wealth), nil)
		bRefused(c, bDepositMsg(c, "funder", "d", r.Vault, 0), nil)
		other := bDepositMsg(c, "funder", "d", r.Vault, 1)
		other.Amount.Denom = Denom2
		bRefused(c, other, nil)
		c.FreezeSends(Denom, true)
		bRefused(c, bDepositMsg(c, "funder", "d", r.Vault, 1), nil)
	})

	before := bSnap(c)
	r.Reserve(r.Reservation, r.Obligation, Advance)
	c.RequireEvent("FundsReserved", r.Reservation)
	bUnmoved(c, before)
	require.Equal(t, [3]int64{0, Advance, Advance}, r.GetAvailable())

	c.Fork(t, "one more base unit", func(t *testing.T, c *Chain) {
		r := r.With(c)
		bRefused(c, bReserveMsg(r, "fund/more", 1), pledgeway.ErrInsufficient)
		bRefused(c, bWithdrawMsg(c, "funder", "w", r.Vault, 1, "funder"), pledgeway.ErrInsufficient)
		bRefused(c, bReserveMsg(r, r.Reservation, 1), nil, "an ID was used twice")
	})
	c.Fork(t, "release", func(t *testing.T, c *Chain) {
		r := r.With(c)
		for _, who := range []string{"mallory", "supplier", "operator", "guardian"} {
			msg := bReleaseMsg(r)
			msg.Owner = c.Actor(who).String()
			bRefused(c, msg, pledgeway.ErrUnauthorized, who)
		}
		bRefused(c, &collateral.MsgExpire{Signer: c.Actor("stranger").String(), Reservation: r.Reservation}, nil, "expired early")
		require.EqualValues(t, Advance, Must[collateral.MsgReleaseResponse](c, bReleaseMsg(r)).Released.Int64())
		require.Equal(t, [3]int64{Advance, Advance, 0}, r.GetAvailable())
		bRefused(c, bReleaseMsg(r), pledgeway.ErrState)
		bRefused(c, bReserveMsg(r, r.Reservation, 1), nil, "a closed reservation's ID was used again")
		c.OK(bWithdrawMsg(c, "funder", "w", r.Vault, Advance, "funder"))
		bMoved(c, start, nil)
		require.Equal(t, [3]int64{0, 0, 0}, r.GetAvailable())
	})
	c.Fork(t, "expiry at equality", func(t *testing.T, c *Chain) {
		r := r.With(c)
		c.OK(bReleaseMsg(r))
		msg := bReserveMsg(r, "fund/short", Advance)
		msg.Expires = c.In(3)
		c.OK(msg)
		expire := &collateral.MsgExpire{Signer: c.Actor("stranger").String(), Reservation: "fund/short"}
		c.NextBlock(2)
		bRefused(c, expire, nil)
		c.NextBlock(1)
		c.OK(expire)
		require.Equal(t, [3]int64{Advance, Advance, 0}, r.GetAvailable())
		bRefused(c, expire, nil)
	})
	c.Fork(t, "a direct transfer is unmatched, not available", func(t *testing.T, c *Chain) {
		r := r.With(c)
		send := &banktypes.MsgSend{FromAddress: c.Actor("mallory").String(), ToAddress: c.Escrow().String(), Amount: sdk.NewCoins(sdk.NewInt64Coin(Denom, 777))}
		if _, err := c.Tx(send); err != nil {
			// The bank refuses it, so only a module could send there.
			require.NoError(t, c.App.Keepers.BankKeeper.SendCoins(c.Ctx, c.Actor("mallory").Acc(), c.Escrow(), send.Amount))
		}
		require.Equal(t, [3]int64{0, Advance, Advance}, r.GetAvailable())
		un, err := c.Collateral().Unmatched(c.Ctx, &collateral.QueryUnmatchedRequest{Denom: Denom})
		require.NoError(t, err)
		require.EqualValues(t, 777, un.Unmatched.Int64())
		bRefused(c, bWithdrawMsg(c, "funder", "w", r.Vault, 1, "funder"), nil)
		c.Restart()
		bSolvent(c, r.Vault)
	})
	c.Fork(t, "after import", func(t *testing.T, c *Chain) {
		r := r.With(c)
		c.Restart()
		require.Equal(t, [3]int64{0, Advance, Advance}, r.GetAvailable())
		bRefused(c, bReserveMsg(r, "fund/more", 1), pledgeway.ErrInsufficient)
		r.Deposit("deposit-1", Advance)
		require.Equal(t, [3]int64{0, Advance, Advance}, r.GetAvailable())
		c.OK(bReleaseMsg(r))
		bRefused(c, bReleaseMsg(r), nil)
		require.Equal(t, [3]int64{Advance, Advance, 0}, r.GetAvailable())
	})
}

// CL2: the obligation handler consumes a reservation once, and a transfer
// that fails after validation leaves vault, reservation, budget and
// obligation as they were.
func TestCL2_ConsumeOnce(t *testing.T) {
	for name, fail := range map[string]func(c *Chain, r *R1) (repair func()){
		"denom disabled": func(c *Chain, r *R1) func() {
			c.FreezeSends(Denom, true)
			return func() { c.FreezeSends(Denom, false) }
		},
		"escrow short": func(c *Chain, r *R1) func() { return c.BreakEscrow(Denom) },
	} {
		t.Run(name, func(t *testing.T) {
			c := New(t)
			r := NewR1(c)
			c.OK(bTighten(c, r.Vault, func(rules *policy.Rules) { rules.Budgets = bCap(100_000, 0) }))
			bSubmit(r, "n1")
			bEnqueue(r, "pay", "f")
			repair := fail(c, r)
			bPending(r, "pay")
			require.EqualValues(t, 100_000, bBudget(c, r.Vault))
			repair()
			r.RequireUnpaid()
			before := bSnap(c)
			bPaid(r, "pay")
			c.RequireEvent("ReservationConsumed", r.Reservation)
			r.RequirePaidOnce()
			bMoved(c, before, map[string]int64{bEscrow: -Advance, "supplier": Advance})
			require.EqualValues(t, 5_000, bBudget(c, r.Vault))
			bRefused(c, bReleaseMsg(r), nil, "a consumed reservation was released")
			bRefused(c, &collateral.MsgExpire{Signer: c.Actor("stranger").String(), Reservation: r.Reservation}, nil)
			bSolvent(c, r.Vault)
		})
	}
	t.Run("the supplier's account is blocked by the bank", func(t *testing.T) {
		c := New(t)
		r := NewR1(c)
		// The bank never pays a module account. A claim for one is refused at
		// the start, and money reserved for one can still be released.
		terms := r.Terms
		terms.Supplier = c.Gov()
		bRefused(c, &obligations.MsgOpenObligation{Signer: terms.Servicer, Id: "trade/gov", Terms: terms}, nil)
		c.OK(bDepositMsg(c, "funder", "d", r.Vault, 900))
		msg := bReserveMsg(r, "fund/gov", 900)
		msg.Beneficiary = c.Gov()
		if _, err := c.Tx(msg); err == nil {
			n := *r
			n.Reservation = msg.Id
			c.OK(bReleaseMsg(&n))
		}
		require.Equal(t, [3]int64{900, Advance + 900, Advance}, r.GetAvailable())
	})
}

// CL2 and step 4 of the shared fixture: a second namespace funds a guarantee
// with 25,000, reserves 20,000 and cannot take it back under a valid claim.
func TestCL2_Guarantee(t *testing.T) {
	c := New(t)
	start := bSnap(c)
	g := bNewGuarantee(c, c.In(20), true)
	bMoved(c, start, map[string]int64{"guarantor": -25_000, bEscrow: 25_000})
	require.Equal(t, [3]int64{5_000, 25_000, 20_000}, bLedger(c, g.Vault))
	expire := &collateral.MsgExpire{Signer: c.Actor("stranger").String(), Reservation: g.Reservation}
	release := &collateral.MsgRelease{Owner: c.Actor("guarantor").String(), Reservation: g.Reservation}

	c.Fork(t, "who may claim, and how much", func(t *testing.T, c *Chain) {
		g := g.With(c)
		bRefused(c, g.Claim("mallory", "c1", 1), pledgeway.ErrUnauthorized)
		bRefused(c, g.Claim("guarantor", "c1", 1), pledgeway.ErrUnauthorized)
		bRefused(c, g.Claim("claimant", "c1", 20_001), nil)
		bRefused(c, g.Claim("claimant", "c1", 0), nil)
		bRefused(c, g.Claim("claimant", "c1", -1), nil)
		c.OK(g.Claim("claimant", "c1", 15_000))
		bRefused(c, g.Claim("claimant", "c1", 1), nil, "a claim ID was used twice")
		bRefused(c, g.Claim("claimant", "c2", 5_001), nil, "claims exceed the guarantee")
	})
	c.Fork(t, "a claim blocks release and expiry", func(t *testing.T, c *Chain) {
		g := g.With(c)
		c.OK(g.Claim("claimant", "c1", 12_000))
		bRefused(c, release, nil)
		swap := &collateral.MsgReplaceReservation{
			Owner: c.Actor("guarantor").String(), Reservation: g.Reservation, NewId: "guard/G2", Beneficiary: c.Actor("mallory").String(),
			Purpose: "guard/G2", Expires: c.In(5), Amount: sdkmath.NewInt(20_000),
		}
		bRefused(c, swap, nil, "a claimed guarantee was redirected")
		swap.Beneficiary, swap.Amount = c.Actor("claimant").String(), sdkmath.NewInt(11_999)
		bRefused(c, swap, nil, "coverage fell below the open claim")
		c.NextBlock(25)
		bRefused(c, expire, nil)
		bRefused(c, release, nil)
		bRefused(c, &collateral.MsgCloseClaim{Signer: c.Actor("mallory").String(), Reservation: g.Reservation, ClaimId: "c1", Reason: "x"}, pledgeway.ErrUnauthorized)

		c.Fork(t, "until it is withdrawn", func(t *testing.T, c *Chain) {
			c.OK(&collateral.MsgCloseClaim{Signer: c.Actor("claimant").String(), Reservation: g.Reservation, ClaimId: "c1", Reason: "settled"})
			require.Equal(t, collateral.ClaimState_CLAIM_STATE_WITHDRAWN, bClaims(c, g.Reservation)["c1"])
			c.OK(expire)
			require.Equal(t, [3]int64{25_000, 25_000, 0}, bLedger(c, g.Vault))
			bRefused(c, expire, nil)
			bRefused(c, release, nil)
			bRefused(c, g.With(c).Claim("claimant", "c2", 1), nil)
		})
		c.Fork(t, "or rejected by the namespace owner", func(t *testing.T, c *Chain) {
			c.OK(&collateral.MsgCloseClaim{Signer: c.Actor("guarantor").String(), Reservation: g.Reservation, ClaimId: "c1", Reason: "not covered"})
			require.Equal(t, collateral.ClaimState_CLAIM_STATE_REJECTED, bClaims(c, g.Reservation)["c1"])
			c.OK(expire)
			require.Equal(t, [3]int64{25_000, 25_000, 0}, bLedger(c, g.Vault))
		})
	})
	c.Fork(t, "a claim is paid once", func(t *testing.T, c *Chain) {
		g, before := g.With(c), bSnap(c)
		c.OK(g.Claim("claimant", "c1", 12_000))
		id, err := g.Pay("c1", "claimant", "p1", 12_000)
		require.NoError(t, err)
		second, err := g.Pay("c1", "claimant", "p2", 12_000)
		for _, bad := range []string{"mallory", "guarantor"} {
			if in, err := g.Pay("c1", bad, "to-"+bad, 12_000); err == nil {
				bRefused(c, bFill(c, "worker", in, "f", 12_000), nil, "paid %s", bad)
			}
		}
		c.OK(bFill(c, "worker", id, "f1", 12_000))
		require.Equal(t, collateral.ClaimState_CLAIM_STATE_PAID, bClaims(c, g.Reservation)["c1"])
		paid := map[string]int64{bEscrow: -12_000, "claimant": 12_000}
		bMoved(c, before, paid)
		c.OK(bFill(c, "worker", id, "f1", 12_000)) // an exact retry
		bRefused(c, bFill(c, "worker", id, "f2", 12_000), nil)
		if err == nil {
			bRefused(c, bFill(c, "worker", second, "f", 12_000), nil)
		}
		bMoved(c, before, paid)
		require.Equal(t, [3]int64{5_000, 13_000, 8_000}, bLedger(c, g.Vault))
		require.EqualValues(t, 8_000, Must[collateral.MsgReleaseResponse](c, release).Released.Int64())
		require.Equal(t, [3]int64{13_000, 13_000, 0}, bLedger(c, g.Vault))
		bSolvent(c, g.Vault)
	})
	c.Fork(t, "a failed payment keeps claim and guarantee", func(t *testing.T, c *Chain) {
		g := g.With(c)
		c.OK(g.Claim("claimant", "c1", 20_000))
		id, err := g.Pay("c1", "claimant", "p1", 20_000)
		require.NoError(t, err)
		c.FreezeSends(Denom, true)
		bRefused(c, bFill(c, "worker", id, "f1", 20_000), nil)
		require.Equal(t, collateral.ClaimState_CLAIM_STATE_OPEN, bClaims(c, g.Reservation)["c1"])
		c.FreezeSends(Denom, false)
		before := bSnap(c)
		c.OK(bFill(c, "worker", id, "f1", 20_000))
		bMoved(c, before, map[string]int64{bEscrow: -20_000, "claimant": 20_000})
		bRefused(c, release, nil)
	})
	c.Fork(t, "after import one terminal disposition each", func(t *testing.T, c *Chain) {
		g := g.With(c)
		c.OK(g.Claim("claimant", "c1", 20_000))
		id, err := g.Pay("c1", "claimant", "p1", 20_000)
		require.NoError(t, err)
		c.Restart()
		before := bSnap(c)
		c.NextBlock(1)
		bRefused(c, release, nil)
		c.OK(bFill(c, "worker", id, "f1", 20_000))
		c.Restart()
		for _, msg := range []sdk.Msg{release, expire, g.Claim("claimant", "c2", 1), bFill(c, "worker", id, "f2", 20_000)} {
			bRefused(c, msg, nil)
		}
		c.OK(bFill(c, "worker", id, "f1", 20_000))
		c.NextBlock(30)
		bRefused(c, expire, nil)
		bMoved(c, before, map[string]int64{bEscrow: -20_000, "claimant": 20_000})
		require.Equal(t, [3]int64{5_000, 5_000, 0}, bLedger(c, g.Vault))
	})
	t.Run("partial consumption needs permission", func(t *testing.T) {
		c := New(t)
		g := bNewGuarantee(c, c.In(20), false)
		if _, err := c.Tx(g.Claim("claimant", "c1", 12_000)); err != nil {
			return
		}
		if id, err := g.Pay("c1", "claimant", "p1", 12_000); err == nil {
			bRefused(c, bFill(c, "worker", id, "f1", 12_000), nil)
		}
	})
}

// CL2: a reservation is replaced at once, and never redirected in place.
func TestCL2_Replace(t *testing.T) {
	c := New(t)
	r := NewR1(c)
	swap := func(c *Chain, id string, amount int64) *collateral.MsgReplaceReservation {
		return &collateral.MsgReplaceReservation{
			Owner: c.Actor("funder").String(), Reservation: r.Reservation, NewId: id, Beneficiary: c.Actor("supplier2").String(),
			Purpose: "trade/R9", Expires: c.In(100), Amount: sdkmath.NewInt(amount),
		}
	}
	bRefused(c, swap(c, "fund/R9", Advance+1), pledgeway.ErrInsufficient)
	bRefused(c, swap(c, r.Reservation, Advance), nil, "changed in place")
	bad := swap(c, "fund/R9", Advance)
	bad.Owner = c.Actor("mallory").String()
	bRefused(c, bad, pledgeway.ErrUnauthorized)

	before := bSnap(c)
	c.OK(swap(c, "fund/R9", 90_000))
	bUnmoved(c, before)
	require.Equal(t, [3]int64{5_000, Advance, 90_000}, r.GetAvailable())
	old, now := r.GetReservation(r.Reservation), r.GetReservation("fund/R9")
	require.Equal(t, collateral.ReservationState_RESERVATION_STATE_REPLACED, old.State)
	require.Equal(t, "fund/R9", old.ReplacedBy)
	require.Equal(t, c.Actor("supplier").String(), old.Beneficiary)
	require.Equal(t, c.Actor("supplier2").String(), now.Beneficiary)
	bRefused(c, bReleaseMsg(r), nil)
	bRefused(c, swap(c, "fund/R10", 1), nil, "replaced twice")
	bSolvent(c, r.Vault)
}

// Nobody reaches another owner's money through names, vaults or genesis.
func TestAttack_CollateralOwnership(t *testing.T) {
	c := New(t)
	r := NewR1(c)
	g := bNewGuarantee(c, c.In(100), true)
	bad := c.Actor("mallory").String()

	c.Fork(t, "foreign vaults and names", func(t *testing.T, c *Chain) {
		create := &collateral.MsgCreateVault{Owner: bad, Id: "fund/evil", Handlers: []string{"obligations.fund"}, Denoms: []string{Denom}, Backend: collateral.Backend_BACKEND_ESCROW}
		bRefused(c, create, pledgeway.ErrUnauthorized)
		c.OK(&policy.MsgCreateNamespace{Owner: bad, Name: "evil"})
		create.Id = "evil/v"
		c.OK(create)
		c.OK(bDepositMsg(c, "mallory", "d", "evil/v", 100))
		bRefused(c, bWithdrawMsg(c, "mallory", "w", "evil/v", 101, "mallory"), nil, "took another vault's escrow")
		bRefused(c, bWithdrawMsg(c, "mallory", "w", r.Vault, 1, "mallory"), nil)
		bRefused(c, bWithdrawMsg(c, "mallory", "w", g.Vault, 1, "mallory"), nil)
		bRefused(c, bWithdrawMsg(c, "supplier", "w", r.Vault, 1, "supplier"), nil)
		msg := bReserveMsg(r.With(c), "fund/mine", 100)
		msg.Signer, msg.Vault, msg.Beneficiary = bad, "evil/v", bad
		bRefused(c, msg, nil, "a reservation outside the vault's namespace")
		msg.Id, msg.Vault = "evil/mine", r.Vault
		bRefused(c, msg, nil)
		bRefused(c, bWithdrawMsg(c, "funder", "w", g.Vault, 1, "funder"), nil)
		bSolvent(c, r.Vault, g.Vault, "evil/v")
	})
	c.Fork(t, "a claim on the wrong kind of reservation", func(t *testing.T, c *Chain) {
		bRefused(c, &collateral.MsgOpenClaim{Beneficiary: r.Terms.Supplier, Reservation: r.Reservation, ClaimId: "c", Amount: sdkmath.NewInt(Advance)}, nil)
	})
	c.Fork(t, "a genesis with more credit than money", func(t *testing.T, c *Chain) {
		for old, new := range map[string]string{`"credited":"95000"`: `"credited":"95001"`, `"reserved":"95000"`: `"reserved":"94999"`, `"remaining":"95000"`: `"remaining":"94999"`} {
			c.ImportFails("collateral", func(state []byte) []byte {
				var out bytes.Buffer
				require.NoError(t, compactJSON(&out, state))
				require.Contains(t, out.String(), old)
				return bytes.Replace(out.Bytes(), []byte(old), []byte(new), 1)
			})
		}
	})
}
