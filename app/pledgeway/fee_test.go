package pledgeway_test

import (
	"fmt"
	"testing"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	distrkeeper "github.com/cosmos/cosmos-sdk/x/distribution/keeper"
	distrtypes "github.com/cosmos/cosmos-sdk/x/distribution/types"
	"github.com/stretchr/testify/require"

	obligations "github.com/terra-money/core/v2/x/obligations/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	tokenfactory "github.com/terra-money/core/v2/x/tokenfactory/types"
)

const feeBps = 10 // 0.10%

func feeParams(c *Chain, bps uint32, who string) *obligations.MsgUpdateParams {
	c.t.Helper()
	res, err := c.Obligations().Params(c.Ctx, &obligations.QueryParamsRequest{})
	require.NoError(c.t, err)
	p := res.Params
	p.ServicingFeeBps, p.ServicingFeeRecipient = bps, ""
	if who != "" {
		p.ServicingFeeRecipient = bAddress(c, who)
	}
	return &obligations.MsgUpdateParams{Authority: c.Gov(), Params: p}
}

// withFee puts the fee in front of the funder's share.
func withFee(c *Chain, bps uint32, who string) func(*obligations.Terms) {
	return func(t *obligations.Terms) {
		t.Waterfall = append([]obligations.Tier{{Recipient: bAddress(c, who), Bps: bps, Fixed: sdkmath.ZeroInt(), Label: "servicing"}}, t.Waterfall...)
	}
}

func feeOpenMsg(r *R1, name string, edit func(*obligations.Terms)) *obligations.MsgOpenObligation {
	terms := r.Terms
	if edit != nil {
		edit(&terms)
	}
	return &obligations.MsgOpenObligation{Signer: r.Actor("servicer").String(), Id: r.NS + "/" + name, Terms: terms}
}

// feeSettle pays every tier what it is due and not yet paid, and returns
// whether that closed the obligation.
func feeSettle(r *R1, step string, to ...string) (closed bool) {
	r.t.Helper()
	due, paid := bTiers(r.Chain, r.Obligation)
	require.Len(r.t, due, len(to))
	for i, who := range to {
		left := due[i] - paid[i]
		require.GreaterOrEqual(r.t, left, int64(0), "a tier was overpaid")
		if left == 0 {
			continue
		}
		op := fmt.Sprintf("%s-%d", step, i)
		res := bRemit(r.Chain, "m-"+op, bTransfer(r.Chain, "t-"+op, who, left), bTierAlloc(r.Obligation, uint32(i), left))
		closed = len(res.Closed) == 1
	}
	return closed
}

// The community pool gets 100 of 100,000 and the funder 99,900. The obligation stays open
// until both have been paid.
func TestFee_PaidExactlyAndBeforeClosing(t *testing.T) {
	c := New(t)
	r := NewR1(c)
	c.OK(feeParams(c, feeBps, bPool))
	for name, edit := range map[string]func(*obligations.Terms){
		"no fee":         nil,
		"a lower fee":    withFee(c, feeBps-1, bPool),
		"a higher fee":   withFee(c, feeBps+1, bPool),
		"another's fee":  withFee(c, feeBps, "servicer"),
		"the fee second": func(t *obligations.Terms) { withFee(c, feeBps, bPool)(t); withFee(c, 1, "servicer")(t) },
	} {
		_, err := c.Tx(feeOpenMsg(r, "F", edit))
		require.ErrorContains(t, err, "servicing fee", name)
		bRefused(c, feeOpenMsg(r, "F", edit), nil, name)
	}

	// The buyer signs the terms with the fee in them.
	open := feeOpenMsg(r, "F", withFee(c, feeBps, bPool))
	commitment := Must[obligations.MsgOpenObligationResponse](c, open).Commitment
	without := Commitment(ChainID, open.Id, r.Terms)
	require.NotEqual(t, without, commitment)
	require.Error(t, r.tryApprove(open.Id, r.ApprovalStatement(open.Id, open.Terms, without, "approval-without-fee"), r.BuyerKey))

	n := bFunded(r, "G", "supplier2", Face, Advance, withFee(c, feeBps, bPool))
	before := bSnap(c)
	bCollect(r, "c1", bReceipt(r, "b1", Face), bAlloc(n.Obligation, Face))
	bUnmoved(c, before)
	due, _ := bTiers(c, n.Obligation)
	require.Equal(t, []int64{100, 99_900}, due)

	toFunder := bTransfer(c, "t1", "funder", 99_900)
	bRefused(c, bRemitMsg(c, "m0", toFunder, bTierAlloc(n.Obligation, 0, 100)), nil, "the funder's money counted as the fee")
	require.Empty(t, bRemit(c, "m1", toFunder, bTierAlloc(n.Obligation, 1, 99_900)).Closed, "closed before the fee was paid")
	for _, who := range []string{"servicer", "resolver"} {
		bRefused(c, bClose(c, who, n.Obligation), nil, "closed before the fee was paid")
	}
	short := bTransfer(c, "t2", bPool, 99)
	require.Empty(t, bRemit(c, "m2", short, bTierAlloc(n.Obligation, 0, 99)).Closed)
	last := bTransfer(c, "t3", bPool, 1)
	require.Equal(t, []string{n.Obligation}, bRemit(c, "m3", last, bTierAlloc(n.Obligation, 0, 1)).Closed)
	bMoved(c, before, map[string]int64{"servicer": -Face, "funder": 99_900, bPool: 100})
	require.Equal(t, bClosedState, bOb(c, n.Obligation).State)

	extra := bTransfer(c, "t4", bPool, 1)
	bRefused(c, bRemitMsg(c, "m4", extra, bTierAlloc(n.Obligation, 0, 1)), nil, "the fee was paid twice")
}

// Only an invoice payment reaches the community pool's account, because only
// that is credited to the pool. The fee is in the pool after an export, and
// governance can spend it.
func TestFee_IsTheCommunityPools(t *testing.T) {
	c := New(t)
	r := NewR1(c)
	params, err := c.Obligations().Params(c.Ctx, &obligations.QueryParamsRequest{})
	require.NoError(t, err)
	require.Equal(t, bAddress(c, bPool), params.Params.ServicingFeeRecipient)
	require.Zero(t, params.Params.ServicingFeeBps)
	c.OK(feeParams(c, feeBps, bPool))

	n := bFunded(r, "F", "supplier2", Face, Advance, withFee(c, feeBps, bPool))
	bCollect(n, "c1", bReceipt(n, "b1", Face), bAlloc(n.Obligation, Face))
	before := bSnap(c)
	require.True(t, feeSettle(n, "s", bPool, "funder"))
	bMoved(c, before, map[string]int64{"servicer": -Face, bPool: 100, "funder": 99_900})

	coin := sdk.NewCoins(sdk.NewInt64Coin(Denom, 1))
	bRefused(c, &banktypes.MsgSend{FromAddress: c.Actor("servicer").String(), ToAddress: bAddress(c, bPool), Amount: coin}, nil, "a plain payment")
	bRefused(c, feeOpenMsg(r, "S", func(t *obligations.Terms) { t.Supplier = bAddress(c, bPool); withFee(c, feeBps, bPool)(t) }), nil, "the pool as the supplier")
	for _, account := range []string{"gov", "fee_collector", "bonded_tokens_pool", "fees", "incentives"} {
		m := bTransferMsg(c, "servicer", "to-"+account, bPool, 1)
		m.Beneficiary = authtypes.NewModuleAddress(account).String()
		bRefused(c, m, nil, account)
	}

	c.Restart()
	require.Equal(t, before.pooled+100, bPooled(c))
	text, broken := distrkeeper.ModuleAccountInvariant(c.App.Keepers.DistrKeeper)(c.Ctx)
	require.False(t, broken, text)
	after := bSnap(c)
	c.OK(&distrtypes.MsgCommunityPoolSpend{Authority: c.Gov(), Recipient: c.Actor("grantee").String(), Amount: sdk.NewCoins(sdk.NewInt64Coin(Denom, 100))})
	bMoved(c, after, map[string]int64{bPool: -100, "grantee": 100})
}

// The issuer of a denom can have a contract refuse some sends of it. The pool is
// no way around that. This contract refuses to send exactly 100.
func TestFee_SendHooksRun(t *testing.T) {
	c := New(t)
	issuer := c.Actor("funder")
	hook := cDeploy(c, "../../x/tokenfactory/keeper/testdata/no100.wasm", "{}")
	denom := Must[tokenfactory.MsgCreateDenomResponse](c, tokenfactory.NewMsgCreateDenom(issuer.String(), "dollar")).NewTokenDenom
	c.OK(tokenfactory.NewMsgMint(issuer.String(), sdk.NewInt64Coin(denom, 1_000)))
	info := c.App.Keepers.WasmKeeper.GetContractInfo(c.Ctx, sdk.MustAccAddressFromBech32(hook))
	params := c.App.Keepers.TokenFactoryKeeper.GetParams(c.Ctx)
	params.WhitelistedHooks = []*tokenfactory.WhitelistedHook{{CodeID: info.CodeID, DenomCreator: issuer.String()}}
	c.OK(&tokenfactory.MsgUpdateParams{Authority: c.Gov(), Params: params})
	c.OK(tokenfactory.NewMsgSetBeforeSendHook(issuer.String(), denom, hook))

	pay := func(op string, amount int64) *obligations.MsgTransfer {
		m := bTransferMsg(c, "funder", op, bPool, amount)
		m.Amount.Denom = denom
		return m
	}
	bRefused(c, pay("refused", 100), nil, "the hook was skipped")
	c.OK(pay("paid", 99))
	p, err := c.App.Keepers.DistrKeeper.FeePool.Get(c.Ctx)
	require.NoError(t, err)
	require.Equal(t, "99", p.CommunityPool.AmountOf(denom).TruncateInt().String())
	text, broken := distrkeeper.ModuleAccountInvariant(c.App.Keepers.DistrKeeper)(c.Ctx)
	require.False(t, broken, text)
}

// The fee is a share of all that was collected so far, rounded down, so it
// does not matter in how many payments the buyer's money arrives.
func TestFee_DoesNotDependOnTheSplit(t *testing.T) {
	const face, fee = 123_457, 123
	c := New(t)
	r := NewR1(c)
	c.OK(feeParams(c, feeBps, bPool))
	n := bFunded(r, "F", "supplier2", face, 100_000, withFee(c, feeBps, bPool))
	var small []int64 // on its own, each of these would carry no fee
	for left := int64(face); left > 0; left -= 9_999 {
		small = append(small, min(left, 9_999))
	}
	for name, parts := range map[string][]int64{
		"one payment":     {face},
		"two payments":    {60_000, face - 60_000},
		"one unit first":  {1, face - 1},
		"one unit last":   {face - 1, 1},
		"around a unit":   {999, 1, 999, 1, 1_999, face - 3_999},
		"many payments":   small,
		"uneven payments": {7, 123, 45_678, 1_001, face - 7 - 123 - 45_678 - 1_001},
	} {
		// Paying out after each collection or once at the end is the same.
		for _, each := range []bool{true, false} {
			n.ForkR1(t, fmt.Sprintf("%s/pay each time %v", name, each), func(t *testing.T, n *R1) {
				c, before, total, closed := n.Chain, bSnap(n.Chain), int64(0), false
				for i, part := range parts {
					total += part
					bCollect(n, fmt.Sprintf("c%d", i), bReceipt(n, fmt.Sprintf("b%d", i), part), bAlloc(n.Obligation, part))
					due, _ := bTiers(c, n.Obligation)
					require.Equal(t, []int64{total * feeBps / 10_000, total - total*feeBps/10_000}, due)
					if each || total == face {
						require.False(t, closed)
						closed = feeSettle(n, fmt.Sprint(i), bPool, "funder")
					}
				}
				require.True(t, closed)
				bMoved(c, before, map[string]int64{"servicer": -face, bPool: fee, "funder": face - fee})
			})
		}
	}
}

// A fraction of the smallest unit stays with the funder.
func TestFee_Rounding(t *testing.T) {
	c := New(t)
	r := NewR1(c)
	c.OK(feeParams(c, feeBps, bPool))
	for face, fee := range map[int64]int64{1: 0, 999: 0, 1_000: 1, 1_001: 1, 1_999: 1, 2_000: 2, 999_999: 999} {
		name := fmt.Sprintf("F%d", face)
		n := bFunded(r, name, "supplier2", face, face, withFee(c, feeBps, bPool))
		before := bSnap(c)
		bCollect(n, "c-"+name, bReceipt(n, "b-"+name, face), bAlloc(n.Obligation, face))
		require.True(t, feeSettle(n, name, bPool, "funder"), name)
		bMoved(c, before, map[string]int64{"servicer": -face, bPool: fee, "funder": face - fee})
	}
}

// Governance changes the fee for invoices opened afterwards. One that is
// already open keeps the terms that the buyer signed.
func TestFee_ChangeAffectsOnlyNewInvoices(t *testing.T) {
	c := New(t)
	r := NewR1(c) // opened before there was a fee

	stolen := feeParams(c, feeBps, "mallory")
	stolen.Authority = c.Actor("mallory").String()
	bRefused(c, stolen, pledgeway.ErrUnauthorized)
	bRefused(c, feeParams(c, feeBps, ""), nil, "a fee for nobody")
	bRefused(c, feeParams(c, feeBps, bEscrow), nil, "a fee for the escrow account")

	c.OK(feeParams(c, feeBps, bPool))
	first := bFunded(r, "A", "supplier2", Face, Advance, withFee(c, feeBps, bPool))
	c.OK(feeParams(c, 25, "treasurer"))
	bRefused(c, feeOpenMsg(r, "B", withFee(c, feeBps, bPool)), nil, "the old fee on a new invoice")
	bRefused(c, feeOpenMsg(r, "B", withFee(c, feeBps, "treasurer")), nil, "the old share on a new invoice")
	second := bFunded(r, "B", "supplier2", Face, Advance, withFee(c, 25, "treasurer"))
	c.OK(&obligations.MsgOpenObligation{Signer: c.Actor("servicer").String(), Id: first.Obligation, Terms: first.Terms}) // an exact retry
	c.Restart()
	c.OK(feeParams(c, 0, ""))
	third := bFunded(r, "C", "supplier2", Face, Advance, nil)
	r.Fund()

	before := bSnap(c)
	for _, i := range []struct {
		r  *R1
		to []string
	}{{r, []string{"funder"}}, {first, []string{bPool, "funder"}}, {second, []string{"treasurer", "funder"}}, {third, []string{"funder"}}} {
		name := pledgeway.HashHex([]byte(i.r.Obligation))[:8]
		bCollect(i.r, "c-"+name, bReceipt(i.r, "b-"+name, Face), bAlloc(i.r.Obligation, Face))
		require.True(t, feeSettle(i.r, name, i.to...), i.r.Obligation)
	}
	bMoved(c, before, map[string]int64{"servicer": -4 * Face, bPool: 100, "treasurer": 250, "funder": 4*Face - 350})
}
