package keeper_test

import (
	"errors"
	"testing"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/cosmos/cosmos-sdk/types/query"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/collateral/keeper"
	"github.com/terra-money/core/v2/x/collateral/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	policytypes "github.com/terra-money/core/v2/x/policy/types"
)

// CL1 and B02: deposit and reserve 95,000, refuse one unit more, release once.
func TestReserveAndRelease(t *testing.T) {
	f := newFixture(t)
	f.deposit(95_000)
	require.EqualValues(t, 95_000, f.available())
	f.ok(f.msg.Reserve(f.ctx, f.reserveMsg(r1, 95_000)))
	require.EqualValues(t, 0, f.available())

	f.refused(pledgeway.ErrInsufficient, func() (any, error) { return f.msg.Reserve(f.ctx, f.reserveMsg("acme/r2", 1)) })
	f.refused(pledgeway.ErrInsufficient, func() (any, error) {
		return f.msg.Withdraw(f.ctx, &types.MsgWithdraw{Signer: owner, OperationId: "w", Vault: vault, Amount: coin(1), Recipient: owner})
	})
	f.refused(pledgeway.ErrUnauthorized, func() (any, error) {
		return f.msg.Release(f.ctx, &types.MsgRelease{Owner: stranger, Reservation: r1})
	})
	f.guard.refuse = pledgeway.ErrState.Wrap("the obligation is approved")
	f.refused(pledgeway.ErrState, func() (any, error) { return f.msg.Release(f.ctx, &types.MsgRelease{Owner: owner, Reservation: r1}) })
	f.guard.refuse = nil

	res, err := f.msg.Release(f.ctx, &types.MsgRelease{Owner: owner, Reservation: r1})
	f.ok(res, err)
	require.EqualValues(t, 95_000, res.Released.Int64())
	require.EqualValues(t, 95_000, f.available())
	r := f.reservation(r1)
	require.Equal(t, types.ReservationState_RESERVATION_STATE_RELEASED, r.State)
	require.True(t, r.Remaining.IsZero())
	f.refused(pledgeway.ErrState, func() (any, error) { return f.msg.Release(f.ctx, &types.MsgRelease{Owner: owner, Reservation: r1}) })
	f.at(200)
	f.refused(pledgeway.ErrState, func() (any, error) { return f.msg.Expire(f.ctx, &types.MsgExpire{Signer: stranger, Reservation: r1}) })
}

func TestCreateVault(t *testing.T) {
	f := newFixture(t)
	claimed, err := f.policy.scopes.Get(f.ctx, vault)
	require.NoError(t, err)
	require.Equal(t, owner, claimed, "only the owner may write the vault's first rules")
	f.policy.refuse = pledgeway.ErrConflict.Wrap("someone else has the scope")
	f.ok(f.msg.CreateVault(f.ctx, f.vaultMsg())) // an exact retry claims nothing
	f.refused(pledgeway.ErrConflict, func() (any, error) {
		m := f.vaultMsg()
		m.Id = "acme/v2"
		return f.msg.CreateVault(f.ctx, m)
	})
	f.policy.refuse = nil
	for name, c := range map[string]struct {
		change func(*types.MsgCreateVault)
		want   error
	}{
		"other terms":     {func(m *types.MsgCreateVault) { m.Funders = nil }, pledgeway.ErrConflict},
		"hold backend":    {func(m *types.MsgCreateVault) { m.Id, m.Backend = "acme/v2", types.Backend_BACKEND_HOLD }, pledgeway.ErrNotAllowed},
		"no backend":      {func(m *types.MsgCreateVault) { m.Id, m.Backend = "acme/v2", 0 }, sdkerrors.ErrInvalidRequest},
		"foreign space":   {func(m *types.MsgCreateVault) { m.Id = "other/v" }, pledgeway.ErrUnauthorized},
		"no namespace":    {func(m *types.MsgCreateVault) { m.Id = "nobody/v" }, pledgeway.ErrNotFound},
		"no denom":        {func(m *types.MsgCreateVault) { m.Id, m.Denoms = "acme/v2", nil }, sdkerrors.ErrInvalidRequest},
		"repeated denom":  {func(m *types.MsgCreateVault) { m.Id, m.Denoms = "acme/v2", []string{usd, usd} }, sdkerrors.ErrInvalidRequest},
		"bad funder":      {func(m *types.MsgCreateVault) { m.Id, m.Funders = "acme/v2", []string{"x"} }, sdkerrors.ErrInvalidAddress},
		"too many":        {func(m *types.MsgCreateVault) { m.Id, m.Handlers = "acme/v2", make([]string, 33) }, pledgeway.ErrLimit},
		"bad ID":          {func(m *types.MsgCreateVault) { m.Id = "acme" }, sdkerrors.ErrInvalidRequest},
		"uppercase owner": {func(m *types.MsgCreateVault) { m.Id, m.Owner = "acme/v2", "COSMOS1" }, sdkerrors.ErrInvalidAddress},
	} {
		t.Run(name, func(t *testing.T) {
			m := f.vaultMsg()
			c.change(m)
			f.refused(c.want, func() (any, error) { return f.msg.CreateVault(f.ctx, m) })
		})
	}
}

func TestDeposit(t *testing.T) {
	f := newFixture(t)
	m := types.MsgDeposit{Depositor: funder, OperationId: "d1", Vault: vault, Amount: coin(100)}
	first, err := f.msg.Deposit(f.ctx, &m)
	f.ok(first, err)
	f.deposit(5)
	again, err := f.msg.Deposit(f.ctx, &m)
	f.ok(again, err)
	require.Equal(t, first, again, "a retry returns the first response")
	require.EqualValues(t, 105, f.available())
	require.EqualValues(t, 1_000_000-105, f.balance(funder))

	other := m
	other.Amount = coin(101)
	f.refused(pledgeway.ErrConflict, func() (any, error) { return f.msg.Deposit(f.ctx, &other) })
	try := func(change func(*types.MsgDeposit)) func() (any, error) {
		c := m
		c.OperationId = f.op()
		change(&c)
		return func() (any, error) { return f.msg.Deposit(f.ctx, &c) }
	}
	f.refused(pledgeway.ErrUnauthorized, try(func(m *types.MsgDeposit) { m.Depositor = stranger }))
	f.refused(pledgeway.ErrNotAllowed, try(func(m *types.MsgDeposit) { m.Amount.Denom = "uluna" }))
	f.refused(pledgeway.ErrNotFound, try(func(m *types.MsgDeposit) { m.Vault = "acme/none" }))
	for _, bad := range []sdk.Coin{{}, {Denom: usd}, coin(0), {Denom: usd, Amount: n(-1)}, {Denom: usd, Amount: types.MaxAmount.AddRaw(1)}} {
		f.refused(sdkerrors.ErrInvalidRequest, try(func(m *types.MsgDeposit) { m.Amount = bad }))
	}
	f.refused(nil, try(func(m *types.MsgDeposit) { m.Amount = coin(2_000_000) }))
	f.bank.short = 1
	f.refused(pledgeway.ErrInsufficient, try(func(*types.MsgDeposit) {}))
	f.bank.short, f.bank.disabled = 0, true
	f.refused(nil, try(func(*types.MsgDeposit) {}))
}

func TestWithdraw(t *testing.T) {
	f := newFixture(t)
	f.deposit(1_000)
	m := types.MsgWithdraw{Signer: owner, OperationId: "w1", Vault: vault, Amount: coin(100), Recipient: supplier}
	res, err := f.msg.Withdraw(f.ctx, &m)
	f.ok(res, err)
	require.EqualValues(t, 900, res.Available.Int64())
	require.Equal(t, expected.ActionWithdraw, f.policy.last.Action)
	require.Equal(t, "collateral.withdraw/"+owner+"/w1", f.policy.last.Operation)
	require.Equal(t, supplier, f.policy.last.Recipient)
	require.Equal(t, vault, f.policy.last.Scope)
	f.ok(f.msg.Withdraw(f.ctx, &m))
	require.EqualValues(t, 100, f.balance(supplier), "a retry pays nothing")

	try := func(change func(*types.MsgWithdraw)) func() (any, error) {
		c := m
		c.OperationId = f.op()
		change(&c)
		return func() (any, error) { return f.msg.Withdraw(f.ctx, &c) }
	}
	same := func(*types.MsgWithdraw) {}
	byStranger := func(m *types.MsgWithdraw) { m.Signer = stranger }
	f.refused(pledgeway.ErrUnauthorized, try(byStranger))
	f.refused(nil, try(func(m *types.MsgWithdraw) { m.Recipient = blocked }))
	f.refused(pledgeway.ErrInsufficient, try(func(m *types.MsgWithdraw) { m.Recipient = escrow.String() }))
	f.policy.refuse = pledgeway.ErrHeld
	f.refused(pledgeway.ErrHeld, try(same))
	f.policy.refuse = nil
	for _, spoil := range []func(*fakeBank){
		func(b *fakeBank) { b.fail = errors.New("the send failed") },
		func(b *fakeBank) { b.short = 1 },
		func(b *fakeBank) { b.redirect = addr(stranger) },
		func(b *fakeBank) { b.disabled = true },
	} {
		healthy := *f.bank
		spoil(f.bank)
		f.refused(nil, try(same))
		*f.bank = healthy
	}
	f.policy.granted[stranger+" "+expected.ActionWithdraw] = true
	f.ok(try(byStranger)())
	require.EqualValues(t, 200, f.balance(supplier))
}

func TestReserveRefusals(t *testing.T) {
	f := newFixture(t)
	f.deposit(1_000)
	f.ok(f.msg.Reserve(f.ctx, f.reserveMsg(r1, 400)))
	f.ok(f.msg.Reserve(f.ctx, f.reserveMsg(r1, 400)))
	require.EqualValues(t, 600, f.available(), "a retry reserves nothing more")

	for name, c := range map[string]struct {
		change func(*types.MsgReserve)
		want   error
	}{
		"other terms":        {func(m *types.MsgReserve) { m.Id = r1 }, pledgeway.ErrConflict},
		"foreign namespace":  {func(m *types.MsgReserve) { m.Id = "other/r" }, sdkerrors.ErrInvalidRequest},
		"unknown vault":      {func(m *types.MsgReserve) { m.Vault = "acme/none" }, pledgeway.ErrNotFound},
		"handler not listed": {func(m *types.MsgReserve) { m.Handler = "x" }, pledgeway.ErrNotAllowed},
		"handler not here":   {func(m *types.MsgReserve) { m.Handler = "nobody.home" }, pledgeway.ErrNotAllowed},
		"denom":              {func(m *types.MsgReserve) { m.Amount.Denom = "uluna" }, pledgeway.ErrNotAllowed},
		"zero":               {func(m *types.MsgReserve) { m.Amount = coin(0) }, sdkerrors.ErrInvalidRequest},
		"no deadline":        {func(m *types.MsgReserve) { m.Expires = pledgeway.Deadline{} }, sdkerrors.ErrInvalidRequest},
		"deadline is now":    {func(m *types.MsgReserve) { m.Expires.Height = 10 }, pledgeway.ErrExpired},
		"time is now":        {func(m *types.MsgReserve) { m.Expires.UnixTime = 1_000 }, pledgeway.ErrExpired},
		"beneficiary":        {func(m *types.MsgReserve) { m.Beneficiary = "" }, sdkerrors.ErrInvalidAddress},
		"purpose":            {func(m *types.MsgReserve) { m.Purpose = "a/b/c" }, sdkerrors.ErrInvalidRequest},
		"stranger":           {func(m *types.MsgReserve) { m.Signer = stranger }, pledgeway.ErrUnauthorized},
	} {
		t.Run(name, func(t *testing.T) {
			m := f.reserveMsg("acme/new", 100)
			c.change(m)
			f.refused(c.want, func() (any, error) { return f.msg.Reserve(f.ctx, m) })
		})
	}

	f.policy.granted[stranger+" "+expected.ActionReserve] = true
	m := f.reserveMsg("acme/new", 100)
	m.Signer = stranger
	f.policy.refuse = pledgeway.ErrHeld
	f.refused(pledgeway.ErrHeld, func() (any, error) { return f.msg.Reserve(f.ctx, m) })
	f.policy.refuse = nil
	f.ok(f.msg.Reserve(f.ctx, m))
	require.Equal(t, "collateral.reserve/acme/new", f.policy.last.Operation)
}

// CL2 and B05: the beneficiary is paid once.
func TestConsume(t *testing.T) {
	f := newFixture(t)
	f.deposit(95_000)
	f.ok(f.msg.Reserve(f.ctx, f.reserveMsg(r1, 95_000)))
	req := f.consumeReq(r1, "op", 95_000)

	for name, c := range map[string]struct {
		change func(*expected.ConsumeRequest)
		want   error
	}{
		"handler":           {func(r *expected.ConsumeRequest) { r.Handler = "x" }, pledgeway.ErrNotAllowed},
		"guarantee handler": {func(r *expected.ConsumeRequest) { r.Handler = expected.HandlerGuarantee }, pledgeway.ErrNotAllowed},
		"vault":             {func(r *expected.ConsumeRequest) { r.Vault = "acme/v2" }, sdkerrors.ErrInvalidRequest},
		"denom":             {func(r *expected.ConsumeRequest) { r.Denom = "other" }, sdkerrors.ErrInvalidRequest},
		"beneficiary":       {func(r *expected.ConsumeRequest) { r.Beneficiary = stranger }, pledgeway.ErrUnauthorized},
		"less":              {func(r *expected.ConsumeRequest) { r.Amount = n(94_999) }, sdkerrors.ErrInvalidRequest},
		"more":              {func(r *expected.ConsumeRequest) { r.Amount = n(95_001) }, sdkerrors.ErrInvalidRequest},
		"no amount":         {func(r *expected.ConsumeRequest) { r.Amount = sdkmath.Int{} }, sdkerrors.ErrInvalidRequest},
		"operation":         {func(r *expected.ConsumeRequest) { r.Operation = "a/b" }, sdkerrors.ErrInvalidRequest},
		"signer":            {func(r *expected.ConsumeRequest) { r.Signer = "" }, sdkerrors.ErrInvalidAddress},
	} {
		t.Run(name, func(t *testing.T) {
			bad := req
			c.change(&bad)
			f.refused(c.want, func() (any, error) {
				_, err := f.k.Consume(f.ctx, bad)
				require.True(t, pledgeway.IsTerminal(err))
				return nil, err
			})
		})
	}

	retryable := func(want error, req expected.ConsumeRequest) {
		t.Helper()
		f.refused(want, func() (any, error) {
			_, err := f.k.Consume(f.ctx, req)
			require.False(t, pledgeway.IsTerminal(err))
			return nil, err
		})
	}
	byStranger, missing := req, req
	byStranger.Principal, missing.Reservation = stranger, "acme/none"
	retryable(pledgeway.ErrUnauthorized, byStranger)
	retryable(pledgeway.ErrNotFound, missing)
	for _, refusal := range []error{pledgeway.ErrHeld, pledgeway.ErrDenied} {
		f.policy.refuse = refusal
		retryable(refusal, req)
	}
	f.policy.refuse = nil
	for _, spoil := range []func(*fakeBank){
		func(b *fakeBank) { b.fail = errors.New("the send failed") },
		func(b *fakeBank) { b.short = 1 },
		func(b *fakeBank) { b.redirect = addr(stranger) },
		func(b *fakeBank) { b.disabled = true },
	} {
		healthy := *f.bank
		spoil(f.bank)
		retryable(nil, req)
		*f.bank = healthy
	}

	receipt, err := f.k.Consume(f.ctx, req)
	f.ok(receipt, err)
	require.EqualValues(t, 95_000, f.balance(supplier))
	require.Equal(t, types.ReservationState_RESERVATION_STATE_CONSUMED, f.reservation(r1).State)
	require.True(t, f.reservation(r1).Remaining.IsZero())
	require.Equal(t, "acme/r1/op", receipt.Effect.Id)
	require.Equal(t, "collateral/acme/r1/op", f.policy.last.Operation)
	require.Equal(t, executor, f.policy.last.Signer)
	require.Equal(t, owner, f.policy.last.Principal)

	// The retry comes later, from another executor, under a policy hold.
	f.at(500)
	f.policy.refuse = pledgeway.ErrHeld
	retry := req
	retry.Signer = stranger
	again, err := f.k.Consume(f.ctx, retry)
	f.ok(again, err)
	require.Equal(t, receipt, again)
	require.EqualValues(t, 95_000, f.balance(supplier))
	for _, change := range []func(*expected.ConsumeRequest){
		func(r *expected.ConsumeRequest) { r.Amount = n(1) },
		func(r *expected.ConsumeRequest) { r.Amount = sdkmath.Int{} },
		func(r *expected.ConsumeRequest) { r.Beneficiary = stranger },
		func(r *expected.ConsumeRequest) { r.Principal = stranger },
		func(r *expected.ConsumeRequest) { r.Denom = "other" },
		func(r *expected.ConsumeRequest) { r.Vault = "acme/v2" },
		func(r *expected.ConsumeRequest) { r.Handler = "x" },
	} {
		bad := req
		change(&bad)
		f.refused(pledgeway.ErrConflict, func() (any, error) { return f.k.Consume(f.ctx, bad) })
	}
	other := req
	other.Operation = "op2"
	f.refused(nil, func() (any, error) {
		_, err := f.k.Consume(f.ctx, other)
		require.True(t, pledgeway.IsTerminal(err))
		return nil, err
	})
}

// A hold or denial stops the owner from making reservations, and stops nobody
// from giving them up.
func TestPolicyBindsOwner(t *testing.T) {
	f := newFixture(t)
	f.deposit(1_000)
	for _, id := range []string{r1, "acme/old", "acme/expiring"} {
		f.ok(f.msg.Reserve(f.ctx, f.reserveMsg(id, 100)))
	}
	reserve := func(id string) func() (any, error) {
		return func() (any, error) { return f.msg.Reserve(f.ctx, f.reserveMsg(id, 100)) }
	}
	replace := func(id string) func() (any, error) {
		return func() (any, error) {
			return f.msg.ReplaceReservation(f.ctx, &types.MsgReplaceReservation{
				Owner: owner, Reservation: "acme/old", NewId: id, Beneficiary: stranger, Purpose: "p",
				Expires: pledgeway.Deadline{Height: 100}, Amount: n(50),
			})
		}
	}
	withdraw := func() (any, error) {
		return f.msg.Withdraw(f.ctx, &types.MsgWithdraw{Signer: owner, OperationId: "w", Vault: vault, Amount: coin(1), Recipient: owner})
	}
	cooldown, grant := policytypes.ReasonBeneficiaryCooldown, policytypes.ReasonMissingGrant
	for _, c := range []struct {
		refuse  error
		reasons []string
	}{
		{pledgeway.ErrHeld, nil},
		{pledgeway.ErrHeld, []string{policytypes.ReasonPaused}},
		{pledgeway.ErrHeld, []string{cooldown, policytypes.ReasonPaused}},
		{pledgeway.ErrHeld, []string{policytypes.ReasonFeedStale}},
		{pledgeway.ErrDenied, []string{policytypes.ReasonDestinationBlocked}},
		{pledgeway.ErrDenied, []string{policytypes.ReasonBeneficiaryNotListed}},
		{pledgeway.ErrDenied, []string{grant, policytypes.ReasonPaused}},
	} {
		f.policy.refuse, f.policy.reasons = c.refuse, c.reasons
		f.refused(c.refuse, reserve("acme/new"))
		f.refused(c.refuse, replace("acme/new"))
		f.refused(c.refuse, withdraw)
	}
	require.Equal(t, owner, f.policy.last.Principal)

	f.policy.refuse, f.policy.reasons = pledgeway.ErrHeld, []string{policytypes.ReasonPaused}
	f.ok(reserve(r1)()) // an exact retry makes nothing new
	f.ok(f.msg.Release(f.ctx, &types.MsgRelease{Owner: owner, Reservation: r1}))
	f.at(100)
	f.ok(f.msg.Expire(f.ctx, &types.MsgExpire{Signer: stranger, Reservation: "acme/expiring"}))
	f.at(10)

	f.policy.refuse, f.policy.reasons = pledgeway.ErrDenied, []string{cooldown, grant}
	f.ok(reserve("acme/r3")())
	f.ok(replace("acme/r4")())
	require.Equal(t, expected.ActionReserve+"/acme/r4", f.policy.last.Operation)
	require.Equal(t, stranger, f.policy.last.Recipient)

	// A delegate may prepare during the cooldown too, but needs the grant.
	byStranger := func() (any, error) {
		m := f.reserveMsg("acme/r5", 100)
		m.Signer = stranger
		return f.msg.Reserve(f.ctx, m)
	}
	f.policy.granted[stranger+" "+expected.ActionReserve] = true
	f.refused(pledgeway.ErrDenied, byStranger)
	f.policy.refuse, f.policy.reasons = pledgeway.ErrHeld, []string{cooldown}
	f.ok(byStranger())
	f.refused(pledgeway.ErrHeld, func() (any, error) { return f.k.Consume(f.ctx, f.consumeReq("acme/r3", "op", 100)) })
}

// A decision that only says no rule objects is no authority over a vault.
func TestAllowWithoutGrant(t *testing.T) {
	f := newFixture(t)
	f.deposit(300)
	f.ok(f.msg.Reserve(f.ctx, f.reserveMsg(r1, 100)))
	withdraw := func() (any, error) {
		return f.msg.Withdraw(f.ctx, &types.MsgWithdraw{Signer: stranger, OperationId: "w", Vault: vault, Amount: coin(100), Recipient: stranger})
	}
	reserve := func() (any, error) {
		m := f.reserveMsg("acme/r2", 100)
		m.Signer = stranger
		return f.msg.Reserve(f.ctx, m)
	}
	consume := func() (any, error) {
		req := f.consumeReq(r1, "op", 100)
		req.Principal = stranger
		return f.k.Consume(f.ctx, req)
	}
	for action, do := range map[string]func() (any, error){
		expected.ActionWithdraw: withdraw, expected.ActionReserve: reserve, expected.ActionConsume: consume,
	} {
		f.refused(pledgeway.ErrUnauthorized, do)
		require.Equal(t, action, f.policy.last.Action, "x/policy was asked and allowed it")
		f.policy.granted[stranger+" "+action] = true
		f.ok(do())
	}
}

func TestConsumePartsAndExpiry(t *testing.T) {
	f := newFixture(t)
	f.deposit(100)
	m := f.reserveMsg(r1, 100)
	m.AllowPartial = true
	f.ok(f.msg.Reserve(f.ctx, m))
	f.ok(f.k.Consume(f.ctx, f.consumeReq(r1, "a", 30)))
	require.True(t, f.reservation(r1).IsActive())
	f.refused(pledgeway.ErrInsufficient, func() (any, error) { return f.k.Consume(f.ctx, f.consumeReq(r1, "b", 71)) })
	f.refused(pledgeway.ErrState, func() (any, error) { return f.msg.Expire(f.ctx, &types.MsgExpire{Signer: stranger, Reservation: r1}) })

	f.at(99)
	f.ok(f.k.Consume(f.ctx, f.consumeReq(r1, "b", 20)))
	f.at(100)
	f.refused(pledgeway.ErrExpired, func() (any, error) {
		_, err := f.k.Consume(f.ctx, f.consumeReq(r1, "c", 50))
		require.True(t, pledgeway.IsTerminal(err))
		return nil, err
	})
	f.guard.refuse = pledgeway.ErrState
	f.refused(pledgeway.ErrState, func() (any, error) { return f.msg.Expire(f.ctx, &types.MsgExpire{Signer: stranger, Reservation: r1}) })
	f.guard.refuse = nil
	res, err := f.msg.Expire(f.ctx, &types.MsgExpire{Signer: stranger, Reservation: r1})
	f.ok(res, err)
	require.EqualValues(t, 50, res.Released.Int64())
	require.EqualValues(t, 50, f.available())
	require.Equal(t, types.ReservationState_RESERVATION_STATE_EXPIRED, f.reservation(r1).State)
}

func TestBlockedBeneficiary(t *testing.T) {
	f := newFixture(t)
	f.deposit(10)
	m := f.reserveMsg(r1, 10)
	m.Beneficiary = blocked
	f.ok(f.msg.Reserve(f.ctx, m))
	req := f.consumeReq(r1, "op", 10)
	req.Beneficiary = blocked
	f.refused(sdkerrors.ErrUnauthorized, func() (any, error) { return f.k.Consume(f.ctx, req) })
}

// A denom's send hook can be a contract that owns a vault.
func TestHookCannotMoveEscrow(t *testing.T) {
	f := newFixture(t)
	f.deposit(1_000)
	f.ok(f.msg.Reserve(f.ctx, f.reserveMsg(r1, 100)))
	var nested error
	f.bank.hook = func(ctx sdk.Context) error {
		_, nested = f.msg.Withdraw(ctx, &types.MsgWithdraw{Signer: owner, OperationId: "n", Vault: vault, Amount: coin(100), Recipient: supplier})
		return nil
	}
	f.ok(f.k.Consume(f.ctx, f.consumeReq(r1, "op", 100)))
	require.ErrorIs(t, nested, pledgeway.ErrState)
	require.EqualValues(t, 100, f.balance(supplier))

	// Reserving inside a hook is harmless and sees the lowered ledger.
	f.bank.hook = func(ctx sdk.Context) error {
		_, nested = f.msg.Reserve(ctx, f.reserveMsg("acme/n", 900))
		return nil
	}
	f.refused(nil, func() (any, error) {
		_, err := f.msg.Withdraw(f.ctx, &types.MsgWithdraw{Signer: owner, OperationId: "w", Vault: vault, Amount: coin(901), Recipient: owner})
		return nil, err
	})
	f.ok(f.msg.Withdraw(f.ctx, &types.MsgWithdraw{Signer: owner, OperationId: "w", Vault: vault, Amount: coin(1), Recipient: owner}))
	require.ErrorIs(t, nested, pledgeway.ErrInsufficient)
}

func TestUnmatched(t *testing.T) {
	f := newFixture(t)
	f.deposit(100)
	f.bank.add(f.ctx, escrow, coin(7))
	res, err := f.query.Unmatched(f.ctx, &types.QueryUnmatchedRequest{Denom: usd})
	f.ok(res, err)
	require.EqualValues(t, 7, res.Unmatched.Int64())
	require.EqualValues(t, 100, f.available(), "an unexpected transfer belongs to no vault")
	f.refused(pledgeway.ErrInsufficient, func() (any, error) { return f.msg.Reserve(f.ctx, f.reserveMsg(r1, 101)) })

	// Funds that vanish from escrow stop every payment and break the invariant.
	f.bank.add(f.ctx, escrow, sdk.Coin{Denom: usd, Amount: n(-8)})
	_, broken := f.k.Invariant(f.ctx)
	require.True(t, broken)
	_, err = f.msg.Withdraw(f.ctx, &types.MsgWithdraw{Signer: owner, OperationId: "w", Vault: vault, Amount: coin(1), Recipient: owner})
	require.ErrorIs(t, err, pledgeway.ErrInsufficient)
	_, err = f.query.Available(f.ctx, &types.QueryAvailableRequest{Vault: vault, Denom: usd})
	require.ErrorIs(t, err, pledgeway.ErrInsufficient)
}

func TestReplaceReservation(t *testing.T) {
	f := newFixture(t)
	f.deposit(1_000)
	f.ok(f.msg.Reserve(f.ctx, f.reserveMsg(r1, 400)))
	m := types.MsgReplaceReservation{
		Owner: owner, Reservation: r1, NewId: "acme/r2", Beneficiary: stranger, Purpose: "acme/invoice-2",
		Expires: pledgeway.Deadline{Height: 200}, Amount: n(1_000),
	}
	try := func(change func(*types.MsgReplaceReservation)) func() (any, error) {
		c := m
		change(&c)
		return func() (any, error) { return f.msg.ReplaceReservation(f.ctx, &c) }
	}
	same := func(*types.MsgReplaceReservation) {}
	f.refused(pledgeway.ErrUnauthorized, try(func(m *types.MsgReplaceReservation) { m.Owner = stranger }))
	f.refused(pledgeway.ErrInsufficient, try(func(m *types.MsgReplaceReservation) { m.Amount = n(1_001) }))
	f.refused(pledgeway.ErrConflict, try(func(m *types.MsgReplaceReservation) { m.NewId = r1 }))
	f.refused(pledgeway.ErrExpired, try(func(m *types.MsgReplaceReservation) { m.Expires.Height = 10 }))
	f.guard.refuse = pledgeway.ErrState
	f.refused(pledgeway.ErrState, try(same))
	f.guard.refuse = nil

	f.ok(try(same)())
	f.ok(try(same)()) // an exact retry
	require.EqualValues(t, 0, f.available())
	old, next := f.reservation(r1), f.reservation("acme/r2")
	require.Equal(t, types.ReservationState_RESERVATION_STATE_REPLACED, old.State)
	require.Equal(t, "acme/r2", old.ReplacedBy)
	require.True(t, next.IsActive())
	require.Equal(t, expected.HandlerFund, next.Handler)
	f.refused(pledgeway.ErrState, func() (any, error) { return f.msg.Release(f.ctx, &types.MsgRelease{Owner: owner, Reservation: r1}) })
	f.refused(pledgeway.ErrState, try(func(m *types.MsgReplaceReservation) { m.NewId = "acme/r3" }))
	f.refused(nil, func() (any, error) { return f.k.Consume(f.ctx, f.consumeReq(r1, "op", 400)) })
}

func TestQueries(t *testing.T) {
	f := newFixture(t)
	f.deposit(1_000)
	params := types.DefaultParams()
	params.MaxPageSize = 2
	f.refused(nil, func() (any, error) {
		return f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: owner, Params: params})
	})
	f.refused(nil, func() (any, error) { return f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: gov}) })
	f.ok(f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: gov, Params: params}))
	for _, id := range []string{"acme/a", "acme/b", "acme/c"} {
		f.ok(f.msg.Reserve(f.ctx, f.guaranteeMsg(id, 10)))
	}
	res, err := f.query.Reservations(f.ctx, &types.QueryReservationsRequest{Vault: vault, Pagination: &query.PageRequest{Limit: 50}})
	require.NoError(t, err)
	require.Len(t, res.Reservations, 2)
	res, err = f.query.Reservations(f.ctx, &types.QueryReservationsRequest{Vault: vault, Pagination: &query.PageRequest{Key: res.Pagination.NextKey}})
	require.NoError(t, err)
	require.Len(t, res.Reservations, 1)
	require.Equal(t, "acme/c", res.Reservations[0].Id)
	_, err = f.query.Reservations(f.ctx, &types.QueryReservationsRequest{Vault: vault, Pagination: &query.PageRequest{Offset: 1}})
	require.Error(t, err)

	for _, c := range []string{"1", "2", "3"} {
		f.claim("acme/a", c, 1)
	}
	one, err := f.query.Reservation(f.ctx, &types.QueryReservationRequest{Id: "acme/a"})
	require.NoError(t, err)
	require.Len(t, one.Claims, 2)
	claims, err := f.query.Claims(f.ctx, &types.QueryClaimsRequest{Reservation: "acme/a", Pagination: &query.PageRequest{Limit: 1, Reverse: true}})
	require.NoError(t, err)
	require.Equal(t, "3", claims.Claims[0].ClaimId)
	v, err := f.query.Vault(f.ctx, &types.QueryVaultRequest{Id: vault})
	require.NoError(t, err)
	require.Len(t, v.Ledgers, 2)
	require.EqualValues(t, 30, v.Ledgers[0].Reserved.Int64())
	for _, missing := range []func() (any, error){
		func() (any, error) { return f.query.Vault(f.ctx, &types.QueryVaultRequest{Id: "acme/x"}) },
		func() (any, error) { return f.query.Reservation(f.ctx, &types.QueryReservationRequest{Id: "acme/x"}) },
		func() (any, error) {
			return f.query.Receipts(f.ctx, &types.QueryReceiptsRequest{Reservation: "acme/x"})
		},
		func() (any, error) { return f.query.Unmatched(f.ctx, &types.QueryUnmatchedRequest{}) },
	} {
		_, err := missing()
		require.Error(t, err)
	}
}

func TestRegisterHandler(t *testing.T) {
	require.Equal(t, expected.HandlerGuarantee, types.GuaranteeHandler)
	f := bare(t)
	require.NotPanics(t, func() { f.k.RegisterHandler(expected.HandlerGuarantee, f.k) })
	require.Panics(t, func() { f.k.RegisterHandler(expected.HandlerGuarantee, f.guard) })
	require.Panics(t, func() { f.k.RegisterHandler("x", nil) })
	require.NotNil(t, keeper.NewMsgServerImpl(f.k))
}
