package pledgeway_test

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	sdkmath "cosmossdk.io/math"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	attestation "github.com/terra-money/core/v2/x/attestation/types"
	collateral "github.com/terra-money/core/v2/x/collateral/types"
	obligations "github.com/terra-money/core/v2/x/obligations/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	policy "github.com/terra-money/core/v2/x/policy/types"
	topics "github.com/terra-money/core/v2/x/topics/types"
)

// bWithGas runs one message as a transaction with a gas limit. Running out of
// gas drops the transaction, as BaseApp does. It reports whether it succeeded.
func bWithGas(c *Chain, limit uint64, msg sdk.Msg) (ok bool) {
	ctx, write := c.Ctx.CacheContext()
	ctx = ctx.WithTxBytes([]byte("limited")).WithGasMeter(storetypes.NewGasMeter(limit))
	defer func() {
		if r := recover(); r != nil {
			ok = false
		}
	}()
	_, err := c.App.MsgServiceRouter().Handler(msg)(ctx, msg)
	if err != nil || ctx.GasMeter().IsOutOfGas() {
		return false
	}
	write()
	return true
}

// A caller picks a gas limit that runs out in the middle of a payment or of
// a revocation. Nothing may be left half done.
func TestAttack_GasLimit(t *testing.T) {
	c := New(t)
	r := NewR1(c)
	bSubmit(r, "n1")
	bEnqueue(r, "pay", "f1")
	before := bSnap(c)
	paid, kept := 0, 0
	for limit := uint64(0); limit <= 600_000; limit += 5_000 {
		c.Fork(t, "pay", func(t *testing.T, c *Chain) {
			r := r.With(c)
			ok := bWithGas(c, limit, r.ExecuteMsg("worker", "pay"))
			if ok && r.Command("pay").State == topics.CommandState_COMMAND_STATE_SUCCEEDED {
				paid++
				r.RequirePaidOnce()
			} else {
				kept++
				r.RequireUnpaid()
				require.Equal(t, topics.CommandState_COMMAND_STATE_PENDING, r.Command("pay").State, "gas %d: a lack of gas ended the command", limit)
				bPaid(r, "pay")
			}
			bMoved(c, before, map[string]int64{bEscrow: -Advance, "supplier": Advance})
		})
	}
	require.NotZero(t, paid)
	require.NotZero(t, kept)

	bPaid(r, "pay")
	receipt := r.Collect("bank-1", Face)
	revoked := 0
	for limit := uint64(0); limit <= 600_000; limit += 5_000 {
		c.Fork(t, "revoke", func(t *testing.T, c *Chain) {
			if !bWithGas(c, limit, bRevoke(c, "servicer", receipt)) {
				_, open := bExceptions(c, r.Obligation)
				require.Zero(t, open)
				return
			}
			revoked++
			_, open := bExceptions(c, r.Obligation)
			require.Equal(t, 1, open, "gas %d: the receipt was revoked and no exception opened", limit)
		})
	}
	require.NotZero(t, revoked)
}

// A key that turns out to be compromised withdraws what it signed, also what
// was posted already.
func TestAttack_CompromisedServicerKey(t *testing.T) {
	c := New(t)
	r := NewR1(c)
	r.Fund()
	at := c.Height()
	receipt := r.Collect("bank-1", Face)
	history := bJournal(c, r.Obligation)
	c.NextBlock(1)
	c.OK(&attestation.MsgReportKey{Signer: c.Actor("issuer-recovery").String(), Issuer: r.Servicer, KeyId: r.ServicerKey.ID, CompromisedHeight: at})
	c.Restart()
	c.NextBlock(2)
	_, open := bExceptions(c, r.Obligation)
	require.Equal(t, 1, open)
	require.True(t, bUse(c, receipt).Use.Superseded)
	require.Equal(t, history, bJournal(c, r.Obligation)[:len(history)])
	require.Empty(t, bRemit(c, "m", bTransfer(c, "t", "funder", Face), bAlloc(r.Obligation, Face)).Closed)
	bRefused(c, bClose(c, "servicer", r.Obligation), nil)
}

// Corrections: however a bank record is corrected, posted and reversed, the
// obligations together never show more than its latest amount.
func TestAttack_CorrectionChain(t *testing.T) {
	c := New(t)
	r := NewR1(c)
	r.Fund()
	r2 := bFunded(r, "R2", "supplier2", Face, Advance, nil)
	posted := func() int64 { return bTotals(c, r.Obligation)[1] + bTotals(c, r2.Obligation)[1] }
	correct := func(old string, amount int64) string {
		s := r.ReceiptStatement("bank-1", amount)
		s.Corrects = old
		return r.Attest(s, r.ServicerKey)
	}
	v1 := bReceipt(r, "bank-1", 60_000)
	bCollect(r, "c1", v1, bAlloc(r.Obligation, 60_000))
	v2 := correct(v1, 150_000)
	bRefused(c, r.CollectMsg("c2", v1, bAlloc(r2.Obligation, 1)), nil)
	bRefused(c, r.CollectMsg("c2", v2, bAlloc(r2.Obligation, 90_001)), nil, "the new version counted the old allocation again")
	bCollect(r, "c2", v2, bAlloc(r2.Obligation, 90_000))
	require.EqualValues(t, 150_000, posted())

	all, _ := bExceptions(c, r.Obligation)
	require.Len(t, all, 1)
	c.OK(bResolve(c, "resolver", "s1", all[0].Id, true))
	require.EqualValues(t, 90_000, posted())
	bRefused(c, r.CollectMsg("c3", v2, bAlloc(r.Obligation, 60_001)), nil)
	bCollect(r, "c3", v2, bAlloc(r.Obligation, 60_000))
	require.EqualValues(t, 150_000, posted())
	bRefused(c, r.CollectMsg("c4", v2, bAlloc(r.Obligation, 1)), nil)

	// Down again: both postings of the second version are now in question.
	v3 := correct(v2, 100_000)
	bRefused(c, r.CollectMsg("c5", v3, bAlloc(r2.Obligation, 1)), nil)
	for _, ob := range []string{r.Obligation, r2.Obligation} {
		_, open := bExceptions(c, ob)
		require.Equal(t, 1, open, ob)
	}
	bRefused(c, bRevoke(c, "servicer", v2), nil)
	c.Restart()
	bRefused(c, r.CollectMsg("c5", v3, bAlloc(r2.Obligation, 1)), nil)
}

// Taking over the namespace, or acting above it, does not open its vaults.
func TestAttack_NamespaceTakeover(t *testing.T) {
	c := New(t)
	r := NewR1(c)
	bad := c.Actor("mallory").String()
	c.OK(&policy.MsgTransferNamespace{Owner: c.Actor("funder").String(), Name: "fund", NewOwner: bad})
	bRefused(c, &policy.MsgTransferNamespace{Owner: c.Actor("funder").String(), Name: "fund", NewOwner: c.Actor("funder").String()}, pledgeway.ErrUnauthorized)
	rules := r.VaultRules()
	rules.Admin = bad
	rules.Grants = []policy.Grant{bGrant(c, "mallory", 0, bWithdraw, bConsume, bReserve)}
	bRefused(c, &policy.MsgSetRules{Signer: bad, Rules: rules}, nil)
	rules.Scope = "fund"
	c.OK(&policy.MsgSetRules{Signer: bad, Rules: rules})
	bRefused(c, bWithdrawMsg(c, "mallory", "w", r.Vault, 1, "mallory"), nil)
	c.OK(bReleaseMsg(r)) // the vault's owner still controls it
	bRefused(c, bWithdrawMsg(c, "mallory", "w", r.Vault, 1, "mallory"), nil)
	bSolvent(c, r.Vault)
}

// Governance's rules for the chain hold every vault.
func TestPL2_ChainFloor(t *testing.T) {
	c := New(t)
	r := NewR1(c)
	bSubmit(r, "n1")
	bEnqueue(r, "pay", "f1")
	chain := r.VaultRules()
	chain.Scope, chain.Admin, chain.Budgets = "*", c.Gov(), bCap(Advance, 0)
	c.OK(&policy.MsgSetRules{Signer: c.Gov(), Rules: chain})
	c.Fork(t, "a budget", func(t *testing.T, c *Chain) {
		r := r.With(c)
		c.OK(bDepositMsg(c, "funder", "d", r.Vault, 1))
		c.OK(bWithdrawMsg(c, "funder", "w", r.Vault, 1, "funder"))
		bPending(r, "pay")
	})
	c.Fork(t, "a pause", func(t *testing.T, c *Chain) {
		c.OK(bPause(c, "guardian", "*", "*"))
		bPending(r.With(c), "pay")
	})
	bPaid(r, "pay")
	require.Zero(t, bBudget(c, "*"))
}

// Terms that could not be settled to the cent are refused at the start.
func TestAttack_Terms(t *testing.T) {
	c := New(t)
	r := NewR1(c)
	funder := r.Terms.Funder
	zero := sdkmath.ZeroInt()
	huge, _ := sdkmath.NewIntFromString("1" + strings.Repeat("0", 40))
	rest := obligations.Tier{Recipient: funder, Fixed: zero}
	for name, edit := range map[string]func(*obligations.Terms){
		"no waterfall": func(x *obligations.Terms) { x.Waterfall = nil },
		"nothing takes rest": func(x *obligations.Terms) {
			x.Waterfall = []obligations.Tier{{Recipient: funder, Fixed: sdkmath.NewInt(1)}}
		},
		"rest before the end": func(x *obligations.Terms) { x.Waterfall = []obligations.Tier{rest, rest} },
		"share and fixed": func(x *obligations.Terms) {
			x.Waterfall = []obligations.Tier{{Recipient: funder, Bps: 1, Fixed: sdkmath.NewInt(1)}, rest}
		},
		"share over the whole": func(x *obligations.Terms) {
			x.Waterfall = []obligations.Tier{{Recipient: funder, Bps: 10_001, Fixed: zero}, rest}
		},
		"negative fixed": func(x *obligations.Terms) {
			x.Waterfall = []obligations.Tier{{Recipient: funder, Fixed: sdkmath.NewInt(-5)}, rest}
		},
		"bad recipient":    func(x *obligations.Terms) { x.Waterfall = []obligations.Tier{{Recipient: "terra1nobody", Fixed: zero}} },
		"zero face":        func(x *obligations.Terms) { x.Face = zero },
		"negative face":    func(x *obligations.Terms) { x.Face = sdkmath.NewInt(-1) },
		"huge face":        func(x *obligations.Terms) { x.Face = huge },
		"zero advance":     func(x *obligations.Terms) { x.Advance = zero },
		"negative advance": func(x *obligations.Terms) { x.Advance = sdkmath.NewInt(-1) },
		"no supplier":      func(x *obligations.Terms) { x.Supplier = "" },
		"no resolver":      func(x *obligations.Terms) { x.Resolver = "" },
		"unknown issuer":   func(x *obligations.Terms) { x.BuyerIssuer = "trade/nobody" },
		"foreign issuer":   func(x *obligations.Terms) { x.ServicerIssuer = "fund/servicer" },
		"no denom":         func(x *obligations.Terms) { x.SettlementDenom = "" },
	} {
		terms := r.Terms
		edit(&terms)
		bRefused(c, &obligations.MsgOpenObligation{Signer: terms.Servicer, Id: "trade/bad", Terms: terms}, nil, name)
	}
}

// An altered export that would let money move twice is refused.
func TestAttack_Genesis(t *testing.T) {
	c := New(t)
	r := NewR1(c)
	vault := bVault(r, "b", 10_000, func(rules *policy.Rules) { rules.Budgets = bCap(5_000, 0) })
	c.OK(bWithdrawMsg(c, "funder", "w", vault, 3_000, "stranger"))
	r.Fund()
	r.Collect("bank-1", Face)
	bRemit(c, "m", bTransfer(c, "t", "funder", 60_000), bAlloc(r.Obligation, 60_000))
	c.Fork(t, "unaltered", func(t *testing.T, c *Chain) { c.Restart() })
	for _, a := range []struct{ name, module, old, new string }{
		{"a paid obligation is approved again", "obligations", `"state":"OBLIGATION_STATE_FUNDED"`, `"state":"OBLIGATION_STATE_APPROVED"`},
		{"less was remitted", "obligations", `"remitted":"60000"`, `"remitted":"0"`},
		{"more was collected", "obligations", `"collected":"100000"`, `"collected":"200000"`},
		{"a receipt is unallocated again", "obligations", `"allocated":"100000"`, `"allocated":"0"`},
		{"a transfer is unallocated again", "obligations", `"allocated":"60000"`, `"allocated":"0"`},
		{"a tier was paid less", "obligations", `"paid":"60000"`, `"paid":"0"`},
		{"a consumed reservation is active again", "collateral", `"state":"RESERVATION_STATE_CONSUMED"`, `"state":"RESERVATION_STATE_ACTIVE"`},
		{"the budget holds more than its capacity", "policy", `"available":"2000"`, `"available":"5001"`},
		{"a filled intent is open again", "intents", `"state":"INTENT_STATE_FILLED"`, `"state":"INTENT_STATE_OPEN"`},
	} {
		c.Fork(t, a.name, func(t *testing.T, c *Chain) {
			c.ImportFails(a.module, func(state []byte) []byte {
				var out bytes.Buffer
				require.NoError(t, compactJSON(&out, state))
				require.Contains(t, out.String(), a.old)
				return bytes.Replace(out.Bytes(), []byte(a.old), []byte(a.new), 1)
			})
		})
	}
}

// The servicer cannot pass off somebody else's payment as its remittance.
func TestAttack_ForeignTransfer(t *testing.T) {
	c := New(t)
	r := NewR1(c)
	r.Fund()
	r.Collect("bank-1", Face)
	theirs := Must[obligations.MsgTransferResponse](c, bTransferMsg(c, "mallory", "t", "funder", Face)).TransferId
	bRefused(c, bRemitMsg(c, "m", theirs, bAlloc(r.Obligation, Face)), pledgeway.ErrUnauthorized)

	named := bTransferMsg(c, "mallory", "t2", "funder", Face)
	named.Servicer = c.Actor("servicer").String()
	before := bSnap(c)
	id := Must[obligations.MsgTransferResponse](c, named).TransferId
	require.Equal(t, []string{r.Obligation}, bRemit(c, "m", id, bAlloc(r.Obligation, Face)).Closed)
	bMoved(c, before, map[string]int64{"mallory": -Face, "funder": Face})
	named.Servicer = c.Actor("stranger").String()
	bRefused(c, named, pledgeway.ErrConflict)
	require.Equal(t, collateral.ReservationState_RESERVATION_STATE_CONSUMED, r.GetReservation(r.Reservation).State)
}

// A receipt or a key behind many invoices is withdrawn. Nobody can use the
// rest of the block, before every invoice has its exception, to close one.
func TestAttack_CloseBeforeException(t *testing.T) {
	c := New(t)
	r := NewR1(c)
	const invoices = 30
	var all []*R1
	var batch []obligations.Allocation
	for i := range invoices {
		n := bFunded(r, fmt.Sprintf("S%02d", i), "supplier2", 1_000, 900, nil)
		all = append(all, n)
		batch = append(batch, bAlloc(n.Obligation, 1_000))
	}
	remitAll := func(c *Chain) (closed []string) {
		tx := bTransfer(c, "t", "funder", 1_000*invoices)
		for i, n := range all {
			res := bRemit(c, fmt.Sprintf("m%d", i), tx, bAlloc(n.Obligation, 1_000))
			closed = append(closed, res.Closed...)
			bRefused(c, bClose(c, "servicer", n.Obligation), pledgeway.ErrState)
		}
		return closed
	}
	settle := func(c *Chain) {
		c.importInto(c.Export()) // the first block after it goes on with the work
		c.NextBlock(5)
		for i, n := range all {
			ex, open := bExceptions(c, n.Obligation)
			require.Equal(c.t, 1, open, n.Obligation)
			c.OK(bResolve(c, "resolver", fmt.Sprintf("s%d", i), ex[0].Id, true))
			require.Zero(c.t, bTotals(c, n.Obligation)[1])
			count, total := bCount(bJournal(c, n.Obligation), obligations.EntryKind_ENTRY_KIND_REVERSED)
			require.Equal(c.t, 1, count)
			require.EqualValues(c.t, -1_000, total)
			bRefused(c, bClose(c, "servicer", n.Obligation), pledgeway.ErrState)
		}
	}
	c.Fork(t, "one receipt", func(t *testing.T, c *Chain) {
		id := bReceipt(r.With(c), "batch", 1_000*invoices)
		bCollect(r.With(c), "c", id, batch...)
		c.OK(bRevoke(c, "servicer", id))
		closed := remitAll(c)
		settle(c)
		require.Empty(t, closed, "closed on a receipt that was withdrawn")
	})
	c.Fork(t, "one key", func(t *testing.T, c *Chain) {
		at := c.Height()
		for i, n := range all {
			id := bReceipt(r.With(c), fmt.Sprintf("bank-%d", i), 1_000)
			bCollect(r.With(c), fmt.Sprintf("c%d", i), id, bAlloc(n.Obligation, 1_000))
		}
		c.OK(&attestation.MsgReportKey{Signer: c.Actor("servicer").String(), Issuer: r.Servicer, KeyId: r.ServicerKey.ID, CompromisedHeight: at})
		closed := remitAll(c)
		settle(c)
		require.Empty(t, closed, "closed on receipts whose key was reported")
	})
}
