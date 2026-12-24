package keeper_test

import (
	"errors"
	"fmt"
	"math/rand"
	"slices"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/collateral/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

// world drives random operations over two vaults that share a denom.
type world struct {
	*fixture
	r      *rand.Rand
	closed map[string]types.Reservation
	done   map[string]int
	steps  int
}

func pick[T any](r *rand.Rand, from ...T) T { return from[r.Intn(len(from))] }

func (w *world) vaultID() string { return pick(w.r, vault, "acme/two") }

// newID favours fresh IDs, because a closed one is never free again.
func (w *world) newID() string { return fmt.Sprintf("acme/r%d", w.steps/6+w.r.Intn(6)) }

// resID is usually an active reservation with one of the handlers.
func (w *world) resID(handlers ...string) string {
	g, err := w.k.ExportGenesis(w.ctx)
	require.NoError(w, err)
	var ids []string
	for _, r := range g.Reservations {
		if r.IsActive() && slices.Contains(handlers, r.Handler) {
			ids = append(ids, r.Id)
		}
	}
	if len(ids) == 0 || w.r.Intn(6) == 0 {
		return w.newID()
	}
	return pick(w.r, ids...)
}
func (w *world) amount() int64   { return w.r.Int63n(400) + pick(w.r, int64(0), 1, 1, 1) }
func (w *world) claimID() string { return pick(w.r, "a", "b", "c", "d") }

// step makes one random call and returns its name.
func (w *world) step() (string, error) {
	var err error
	w.steps++
	op := pick(w.r, "donate", "deposit", "deposit", "withdraw", "reserve", "reserve", "consume", "consume", "release", "expire", "replace", "claim", "claim", "close", "fill", "fill")
	switch op {
	case "donate":
		w.bank.add(w.ctx, addr(funder), sdk.Coin{Denom: usd, Amount: n(-1)})
		w.bank.add(w.ctx, escrow, coin(1))
	case "deposit":
		_, err = w.msg.Deposit(w.ctx, &types.MsgDeposit{
			Depositor: pick(w.r, owner, funder, funder, stranger), OperationId: fmt.Sprint(w.r.Intn(400)), Vault: w.vaultID(), Amount: coin(w.amount()),
		})
	case "withdraw":
		_, err = w.msg.Withdraw(w.ctx, &types.MsgWithdraw{
			Signer: pick(w.r, owner, owner, stranger), OperationId: fmt.Sprint(w.r.Intn(400)), Vault: w.vaultID(), Amount: coin(w.amount()),
			Recipient: pick(w.r, owner, supplier, stranger, blocked),
		})
	case "reserve":
		m := w.reserveMsg(w.newID(), w.amount())
		m.Signer, m.Vault, m.AllowPartial = pick(w.r, owner, owner, owner, stranger), w.vaultID(), w.r.Intn(3) > 0
		m.Handler = pick(w.r, expected.HandlerFund, expected.HandlerGuarantee)
		m.Expires = pledgeway.Deadline{Height: w.ctx.BlockHeight() + w.r.Int63n(40)}
		_, err = w.msg.Reserve(w.ctx, m)
	case "consume":
		req := w.consumeReq(w.resID(expected.HandlerFund), w.claimID(), w.amount())
		if r, e := w.k.GetReservation(w.ctx, req.Reservation); e == nil {
			req.Vault = r.Vault
			if w.r.Intn(2) == 0 && r.IsActive() {
				req.Amount = r.Remaining
			}
		}
		req.Principal = pick(w.r, owner, owner, owner, stranger)
		_, err = w.k.Consume(w.ctx, req)
	case "release":
		_, err = w.msg.Release(w.ctx, &types.MsgRelease{Owner: pick(w.r, owner, owner, stranger), Reservation: w.resID(expected.HandlerFund, expected.HandlerGuarantee)})
	case "expire":
		_, err = w.msg.Expire(w.ctx, &types.MsgExpire{Signer: stranger, Reservation: w.resID(expected.HandlerFund, expected.HandlerGuarantee)})
	case "replace":
		_, err = w.msg.ReplaceReservation(w.ctx, &types.MsgReplaceReservation{
			Owner: owner, Reservation: w.resID(expected.HandlerFund, expected.HandlerGuarantee), NewId: w.newID(), Beneficiary: pick(w.r, supplier, supplier, stranger), Purpose: "p",
			Expires: pledgeway.Deadline{Height: w.ctx.BlockHeight() + 1 + w.r.Int63n(40)}, Amount: n(w.amount()),
		})
	case "claim":
		m := types.MsgOpenClaim{Beneficiary: pick(w.r, supplier, supplier, stranger), Reservation: w.resID(expected.HandlerGuarantee), ClaimId: w.claimID(), Amount: n(w.amount())}
		if r, e := w.k.GetReservation(w.ctx, m.Reservation); e == nil && w.r.Intn(2) == 0 && r.IsActive() {
			m.Beneficiary, m.Amount = r.Beneficiary, r.Remaining
		}
		_, err = w.msg.OpenClaim(w.ctx, &m)
	case "close":
		id, claim := w.resID(expected.HandlerFund, expected.HandlerGuarantee), w.claimID()
		if open := w.openClaims(); len(open) > 0 {
			c := pick(w.r, open...)
			id, claim = c.Reservation, c.ClaimId
		}
		_, err = w.msg.CloseClaim(w.ctx, &types.MsgCloseClaim{Signer: pick(w.r, owner, supplier, stranger), Reservation: id, ClaimId: claim})
	case "fill":
		id, claim, amount := w.resID(expected.HandlerFund, expected.HandlerGuarantee), w.claimID(), w.amount()
		if open := w.openClaims(); len(open) > 0 && w.r.Intn(4) > 0 {
			c := pick(w.r, open...)
			id, claim, amount = c.Reservation, c.ClaimId, c.Amount.Int64()
		}
		_, err = w.fill(w.intent(id, claim, amount))
	}
	return op, err
}

func (w *world) openClaims() []types.Claim {
	g, err := w.k.ExportGenesis(w.ctx)
	require.NoError(w, err)
	var open []types.Claim
	for _, c := range g.Claims {
		if c.State == types.ClaimState_CLAIM_STATE_OPEN {
			open = append(open, c)
		}
	}
	return open
}

// upset gives the bank, the policy and the guard a random state.
func (w *world) upset() {
	*w.bank = fakeBank{balances: w.bank.balances}
	w.policy.refuse, w.guard.refuse = nil, nil
	switch w.r.Intn(12) {
	case 0:
		w.bank.fail = errors.New("the send failed after moving funds")
	case 1:
		w.bank.short = 1
	case 2:
		w.bank.redirect = addr(funder)
	case 3:
		w.bank.disabled = true
	case 4:
		w.policy.refuse = pick(w.r, pledgeway.ErrHeld, pledgeway.ErrDenied)
	case 5:
		w.guard.refuse = pledgeway.ErrState
	}
}

func (w *world) supply() (total int64) {
	for _, a := range []string{owner, funder, supplier, stranger, escrow.String()} {
		total += w.balance(a)
	}
	return total
}

// check compares the state with everything that must stay true.
func (w *world) check(supply int64) {
	w.sound()
	require.Equal(w, supply, w.supply(), "money appeared or vanished")
	g, err := w.k.ExportGenesis(w.ctx)
	require.NoError(w, err)
	for _, r := range g.Reservations {
		if old, ok := w.closed[r.Id]; ok {
			require.Equal(w, old, r, "a closed reservation changed")
		} else if !r.IsActive() {
			w.closed[r.Id] = r
		}
	}
}

// TestRandomOperations runs every operation in random order against a bank,
// a policy and a guard that fail at random.
func TestRandomOperations(t *testing.T) {
	done := map[string]int{}
	for seed := int64(0); seed < 40; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			w := &world{fixture: newFixture(t), r: rand.New(rand.NewSource(seed)), closed: map[string]types.Reservation{}, done: done}
			second := w.vaultMsg()
			second.Id = "acme/two"
			w.ok(w.msg.CreateVault(w.ctx, second))
			for _, action := range []string{expected.ActionReserve, expected.ActionWithdraw} {
				w.policy.granted[stranger+" "+action] = seed%2 == 0
			}
			supply := w.supply()
			for i := 0; i < 250; i++ {
				w.upset()
				before := w.dump()
				op, err := w.step()
				if err != nil {
					require.Equal(t, before, w.dump(), "%s failed with %v and left writes behind", op, err)
				} else {
					done[op]++
				}
				w.check(supply)
				if w.r.Intn(4) == 0 {
					w.at(w.ctx.BlockHeight() + 1)
				}
				if w.r.Intn(80) == 0 {
					w.fixture = w.restored()
				}
			}
		})
	}
	for _, op := range []string{"deposit", "withdraw", "reserve", "consume", "release", "expire", "replace", "claim", "close", "fill"} {
		require.Greater(t, done[op], 20, "%s hardly ever succeeded: %v", op, done)
	}
	t.Log(done)
}
