package keeper_test

import (
	"testing"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	intents "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/marketexecution/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

func coin(denom string, n int64) sdk.Coin { return sdk.NewInt64Coin(denom, n) }

// The worked trade of the design: 1,000 test LUNA for 25 test USD, 10 basis
// points for the community and 50 for the wallet.
const (
	workedInput  = 1_000_000_000
	workedGross  = 25_000_000
	workedNet    = 24_875_000
	workedWallet = 125_000
	workedFee    = 1_000_000
)

func (f *fixture) quote(change func(*types.QuotePayload, *intents.IntentDoc)) (string, error) {
	f.Helper()
	p := types.QuotePayload{Input: coin(luna, workedInput), Beneficiary: bob.Addr, Vault: "bob/funds"}
	p.Reservation = f.reserve(bob, expected.HandlerQuote, coin(usd, workedGross), false)
	doc := f.doc(bob, quoteType, coin(usd, workedGross), &p)
	if change != nil {
		change(&p, &doc)
		b, err := p.Marshal()
		require.NoError(f, err)
		doc.Payload = b
	}
	return f.submit(bob, doc)
}

func (f *fixture) accept(quote string, change func(*types.AcceptPayload, *intents.IntentDoc)) (string, error) {
	f.Helper()
	p := types.AcceptPayload{
		Quote: quote, Input: coin(luna, workedInput), OutputDenom: usd, MinOutput: sdkmath.NewInt(workedNet), Beneficiary: alice.Addr,
		OutputFees: []types.OutputFee{{Recipient: wallet.Addr, Bps: 50}}, Fee: f.terms(""), Vault: "alice/funds",
	}
	p.Reservation = f.reserve(alice, expected.HandlerAccept, coin(luna, workedInput+workedFee), false)
	doc := f.doc(alice, takeType, coin(luna, workedInput+workedFee), &p)
	if change != nil {
		change(&p, &doc)
		b, err := p.Marshal()
		require.NoError(f, err)
		doc.Payload = b
	}
	return f.submit(alice, doc)
}

func (f *fixture) trade(quote, accept string) (*types.MsgSettleQuoteResponse, error) {
	return f.msg.SettleQuote(f.ctx, &types.MsgSettleQuote{Executor: solver.Addr, QuoteId: quote, AcceptId: accept})
}

// quoted has enough luna for the worked trade.
func quoted(t *testing.T) *fixture {
	f := newFixture(t)
	f.vaultMore(alice, luna, 20_000_000_000)
	return f
}

func must(t *testing.T) func(string, error) string {
	return func(id string, err error) string { t.Helper(); require.NoError(t, err); return id }
}

func TestWorkedTrade(t *testing.T) {
	f := quoted(t)
	alices, bobs := f.has(alice, luna), f.has(bob, luna)
	quote := must(t)(f.quote(nil))
	accept := must(t)(f.accept(quote, nil))
	res, err := f.trade(quote, accept)
	require.NoError(t, err)
	require.EqualValues(t, bobs+workedInput, f.has(bob, luna))
	require.EqualValues(t, alices-workedInput-workedFee, f.has(alice, luna))
	require.EqualValues(t, workedFee, f.balance(community(), luna))
	require.EqualValues(t, workedNet, f.balance(alice.Addr, usd))
	require.EqualValues(t, workedWallet, f.balance(wallet.Addr, usd))
	require.EqualValues(t, 1_000_000_000-workedGross, f.has(bob, usd))
	require.Zero(t, f.reserved(alice, luna)+f.reserved(bob, usd))
	require.Zero(t, f.balance(types.ClearingAddress().String(), usd)+f.balance(types.ClearingAddress().String(), luna))

	f.restart()
	before := f.dump()
	again, err := f.trade(quote, accept)
	require.NoError(t, err)
	require.True(t, again.Existing)
	require.Equal(t, res.Trade, again.Trade)
	require.Equal(t, before, f.dump())
	require.True(t, pledgeway.IsTerminal(f.refused(pledgeway.ErrConflict, func() error { _, err := f.trade(accept, accept); return err })))
	// Neither side can be used again.
	second := must(t)(f.quote(nil))
	other, err := f.accept("", nil)
	require.NoError(t, err)
	f.refused(nil, func() error { _, err := f.trade(quote, other); return err })
	_, err = f.trade(second, other)
	require.NoError(t, err)
}

func (f *fixture) vaultMore(a account, denom string, amount int64) {
	f.Helper()
	f.bank.Give(f.ctx, a.Addr, coin(denom, amount))
	_, err := f.funds.Deposit(f.ctx, depositOf(a, denom, amount))
	require.NoError(f, err)
}

// MX1 and RFQ2: nothing but what both signed.
func TestTradesThatMustNotSettle(t *testing.T) {
	for name, c := range map[string]struct {
		quote  func(*types.QuotePayload, *intents.IntentDoc)
		accept func(*types.AcceptPayload, *intents.IntentDoc)
		before func(*fixture, string, string)
	}{
		"one unit more":     {accept: func(p *types.AcceptPayload, _ *intents.IntentDoc) { p.MinOutput = sdkmath.NewInt(workedNet + 1) }},
		"another input":     {quote: func(p *types.QuotePayload, _ *intents.IntentDoc) { p.Input.Amount = p.Input.Amount.AddRaw(1) }},
		"input denom":       {quote: func(p *types.QuotePayload, _ *intents.IntentDoc) { p.Input.Denom = "ibc/other" }},
		"output denom":      {accept: func(p *types.AcceptPayload, _ *intents.IntentDoc) { p.OutputDenom = "ibc/other" }},
		"another quote":     {accept: func(p *types.AcceptPayload, _ *intents.IntentDoc) { p.Quote = pledgeway.HashHex([]byte("x")) }},
		"another taker":     {quote: func(p *types.QuotePayload, _ *intents.IntentDoc) { p.Taker = carol.Addr }},
		"another executor":  {accept: func(_ *types.AcceptPayload, d *intents.IntentDoc) { d.Executors = []string{carol.Addr} }},
		"too early":         {quote: func(_ *types.QuotePayload, d *intents.IntentDoc) { d.NotBeforeUnixTime = 5_000 }},
		"at the expiry":     {before: func(f *fixture, _, _ string) { f.ctx = f.ctx.WithBlockHeight(10_000) }},
		"cancelled quote":   {before: func(f *fixture, q, _ string) { _, err := f.cancel(bob, q); require.NoError(f, err) }},
		"cancelled accept":  {before: func(f *fixture, _, a string) { _, err := f.cancel(alice, a); require.NoError(f, err) }},
		"changed fee":       {before: func(f *fixture, _, _ string) { f.setFee(11) }},
		"failed fee":        {before: func(f *fixture, _, _ string) { f.failTo(community()) }},
		"failed payment":    {before: func(f *fixture, _, _ string) { f.failTo(bob.Addr) }},
		"failed output":     {before: func(f *fixture, _, _ string) { f.failTo(alice.Addr) }},
		"failed output fee": {before: func(f *fixture, _, _ string) { f.failTo(wallet.Addr) }},
		"another chain":     {before: func(f *fixture, _, _ string) { f.ctx = f.ctx.WithChainID("other-1") }},
	} {
		t.Run(name, func(t *testing.T) {
			f := quoted(t)
			quote := must(t)(f.quote(c.quote))
			accept := must(t)(f.accept(quote, c.accept))
			if c.before != nil {
				c.before(f, quote, accept)
			}
			f.refused(nil, func() error { _, err := f.trade(quote, accept); return err })
			f.refused(nil, func() error { _, err := f.trade(accept, quote); return err })
		})
	}
}

func TestQuotesThatAreNotAccepted(t *testing.T) {
	f := quoted(t)
	for name, change := range map[string]func(*types.AcceptPayload, *intents.IntentDoc){
		"total cap below the fee": func(_ *types.AcceptPayload, d *intents.IntentDoc) { d.Quantity = sdkmath.NewInt(workedInput) },
		"no minimum":              func(p *types.AcceptPayload, _ *intents.IntentDoc) { p.MinOutput = sdkmath.ZeroInt() },
		"fee":                     func(p *types.AcceptPayload, _ *intents.IntentDoc) { p.Fee.Bps = 0 },
		"too many output fees":    func(p *types.AcceptPayload, _ *intents.IntentDoc) { p.OutputFees[0].Bps = 1_001 },
		"repeated recipient": func(p *types.AcceptPayload, _ *intents.IntentDoc) {
			p.OutputFees = append(p.OutputFees, p.OutputFees[0])
		},
		"fee to clearing": func(p *types.AcceptPayload, _ *intents.IntentDoc) {
			p.OutputFees[0].Recipient = types.ClearingAddress().String()
		},
	} {
		t.Run(name, func(t *testing.T) {
			f.TB = t
			f.refusedAccept(change)
		})
	}
}

func (f *fixture) refusedAccept(change func(*types.AcceptPayload, *intents.IntentDoc)) {
	f.Helper()
	before := len(f.openIntents())
	_, err := f.accept("", change)
	require.Error(f, err)
	require.Len(f, f.openIntents(), before)
}

func (f *fixture) openIntents() []intents.Intent {
	g, err := f.intents.ExportGenesis(f.ctx)
	require.NoError(f, err)
	return g.Intents
}

// MX1: a stale quote is replaced by another that the signed terms allow, and
// competing fills of one slot give one trade.
func TestReplaceAStaleQuote(t *testing.T) {
	f := quoted(t)
	first := must(t)(f.quote(nil))
	second := must(t)(f.quote(nil))
	accept := must(t)(f.accept("", nil))
	_, err := f.cancel(bob, first)
	require.NoError(t, err)
	f.refused(nil, func() error { _, err := f.trade(first, accept); return err })
	_, err = f.trade(second, accept)
	require.NoError(t, err)
	g, err := f.k.ExportGenesis(f.ctx)
	require.NoError(t, err)
	require.Len(t, g.Trades, 1)
	require.Empty(t, g.Uses)
	f.refused(pledgeway.ErrConflict, func() error { _, err := f.trade(first, accept); return err })
}
