package keeper_test

import (
	"errors"
	"testing"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/vaults/types"
	. "github.com/terra-money/core/v2/x/vaults/vaultstest"
)

func amount(i int64) sdkmath.Int { return sdkmath.NewInt(i) }

func newPool(t *testing.T, terms types.Terms) *Chain {
	t.Helper()
	f := New(t)
	f.Create(PoolID, terms)
	for _, a := range []string{Alice, Bob, Mallory, Borrower} {
		f.Give(a, 10_000_000)
	}
	return f
}

func (f *suite) deposit(owner string, n int64) *types.MsgDepositResponse {
	f.Helper()
	res, err := f.Deposit(owner, PoolID, n)
	require.NoError(f, err)
	return res
}

func (f *suite) redeem(owner string, shares sdkmath.Int) *types.MsgRedeemResponse {
	f.Helper()
	res, err := f.Redeem(owner, PoolID, shares)
	require.NoError(f, err)
	return res
}

type suite struct{ *Chain }

func newSuite(t *testing.T, terms types.Terms) *suite { return &suite{newPool(t, terms)} }

func (f *suite) setLine(ceiling, seconds int64) {
	f.Helper()
	_, err := f.Msg.SetLine(f.Ctx, &types.MsgSetLine{
		Manager: Manager, Pool: PoolID, Borrower: Borrower, Ceiling: amount(ceiling), RepayByUnixTime: f.Now() + seconds,
	})
	require.NoError(f, err)
}

func (f *suite) draw(n int64) error {
	_, err := f.Msg.Draw(f.Ctx, &types.MsgDraw{Borrower: Borrower, OperationId: f.Op(), Pool: PoolID, Amount: amount(n)})
	return err
}

func (f *suite) repay(n int64) error {
	_, err := f.Msg.Repay(f.Ctx, &types.MsgRepay{Payer: Borrower, OperationId: f.Op(), Pool: PoolID, Borrower: Borrower, Amount: amount(n)})
	return err
}

func (f *suite) trade(pay, receive sdk.Coin) error {
	_, err := f.Msg.Trade(f.Ctx, &types.MsgTrade{
		Manager: Manager, Counterparty: Bob, OperationId: f.Op(), Pool: PoolID, Pay: pay, Receive: receive,
	})
	return err
}

func usd(n int64) sdk.Coin  { return sdk.NewInt64Coin(USD, n) }
func luna(n int64) sdk.Coin { return sdk.NewInt64Coin(LUNA, n) }

func TestDepositAndRedeemAtOnce(t *testing.T) {
	f := newSuite(t, SimpleTerms())
	got := f.deposit(Alice, 1_000)
	require.Equal(t, amount(1_000_000_000), got.Shares)
	require.Equal(t, got.Shares, f.Shares(Alice, PoolID))
	f.deposit(Bob, 500)
	out := f.redeem(Alice, got.Shares)
	require.Equal(t, amount(1_000), out.Amount)
	require.EqualValues(t, 10_000_000, f.Balance(Alice))
	require.True(t, f.Shares(Alice, PoolID).IsZero())
	f.Sound()
	f.Restart()
	f.Sound()
}

func TestExactRetryMovesNothing(t *testing.T) {
	f := newSuite(t, SimpleTerms())
	msg := &types.MsgDeposit{Owner: Alice, OperationId: "one", Pool: PoolID, Amount: usd(100), MinShares: amount(0)}
	first, err := f.Msg.Deposit(f.Ctx, msg)
	require.NoError(t, err)
	again, err := f.Msg.Deposit(f.Ctx, msg)
	require.NoError(t, err)
	require.Equal(t, first, again)
	require.EqualValues(t, 10_000_000-100, f.Balance(Alice))
	changed := *msg
	changed.Amount = usd(101)
	f.Refused(pledgeway.ErrConflict, func() error { _, err := f.Msg.Deposit(f.Ctx, &changed); return err })
}

func TestDepositRefusals(t *testing.T) {
	terms := SimpleTerms()
	terms.MinDeposit, terms.MaxAssets = amount(10), amount(1_000)
	f := newSuite(t, terms)
	deposit := func(coin sdk.Coin, least int64) func() error {
		return func() error {
			_, err := f.Msg.Deposit(f.Ctx, &types.MsgDeposit{Owner: Alice, OperationId: f.Op(), Pool: PoolID, Amount: coin, MinShares: amount(least)})
			return err
		}
	}
	f.Refused(pledgeway.ErrLimit, deposit(usd(9), 0))
	f.Refused(pledgeway.ErrLimit, deposit(usd(1_001), 0))
	f.Refused(pledgeway.ErrLimit, deposit(usd(100), 100_000_001))
	f.Refused(pledgeway.ErrNotAllowed, deposit(luna(100), 0))
	f.Refused(nil, deposit(sdk.Coin{Denom: USD, Amount: amount(-1)}, 0))
	f.Refused(nil, deposit(sdk.Coin{Denom: USD}, 0))
	f.Bank.Disabled[USD] = true
	f.Refused(nil, deposit(usd(100), 0))
	f.Bank.Disabled[USD] = false
	f.Bank.Tax[USD] = 1
	f.Refused(nil, deposit(usd(100), 0))
	f.Bank.Tax[USD] = 0
	f.Bank.Fail = func(string, string, sdk.Coin) error { return errors.New("no") }
	f.Refused(nil, deposit(usd(100), 0))
	f.Bank.Fail = nil
	_, err := f.Msg.CloseDeposits(f.Ctx, &types.MsgCloseDeposits{Manager: Manager, Pool: PoolID, Closed: true})
	require.NoError(t, err)
	f.Refused(pledgeway.ErrState, deposit(usd(100), 0))
	f.Refused(pledgeway.ErrUnauthorized, func() error {
		_, err := f.Msg.CloseDeposits(f.Ctx, &types.MsgCloseDeposits{Manager: Alice, Pool: PoolID})
		return err
	})
}

func TestOnlyTheOwnerOfSharesRedeems(t *testing.T) {
	f := newSuite(t, SimpleTerms())
	shares := f.deposit(Alice, 1_000).Shares
	f.Refused(pledgeway.ErrInsufficient, func() error { _, err := f.Redeem(Bob, PoolID, shares); return err })
	f.Refused(pledgeway.ErrInsufficient, func() error { _, err := f.Redeem(Alice, PoolID, shares.AddRaw(1)); return err })
}

func TestSendHookCannotReenter(t *testing.T) {
	f := newSuite(t, SimpleTerms())
	shares := f.deposit(Alice, 1_000).Shares
	tried := 0
	f.Bank.Hook = func(ctx sdk.Context, _, _ string, _ sdk.Coin) {
		tried++
		_, err := f.Msg.Redeem(ctx, &types.MsgRedeem{Owner: Alice, OperationId: "again", Pool: PoolID, Shares: shares, MinAmount: amount(0)})
		require.ErrorIs(t, err, pledgeway.ErrState)
		_, err = f.Msg.Claim(ctx, &types.MsgClaim{Signer: Alice, Pool: PoolID, Request: 1})
		require.ErrorIs(t, err, pledgeway.ErrState)
	}
	require.Equal(t, amount(1_000), f.redeem(Alice, shares).Amount)
	require.Positive(t, tried)
	f.Bank.Hook = nil
	f.Sound()
}

// The first depositor buys one unit and gives the pool a fortune, hoping that
// the next deposit rounds to no shares.
func TestFirstDepositorCannotInflate(t *testing.T) {
	for _, gift := range []int64{1, 1_000, 1_000_000, 9_000_000} {
		terms := SimpleTerms()
		terms.SubsidyBps = types.MaxRateBps
		f := newSuite(t, terms)
		shares := f.deposit(Mallory, 1).Shares
		// The reserve is the only way for a gift to reach the shares.
		_, err := f.Msg.FundReserve(f.Ctx, &types.MsgFundReserve{Sponsor: Mallory, OperationId: "gift", Pool: PoolID, Amount: amount(gift)})
		require.NoError(t, err)
		f.EndBlock(100 * types.SecondsPerYear)
		victim := f.deposit(Alice, 1_000_000).Shares
		got := f.redeem(Mallory, shares).Amount.Int64()
		require.LessOrEqual(t, got, 1+gift, "the attack made money")
		back := f.redeem(Alice, victim).Amount.Int64()
		// The rounding of one share is all that can be lost.
		require.GreaterOrEqual(t, back, int64(1_000_000-1-gift/1_000_000), "gift %d", gift)
		f.Sound()
	}
}

func TestDonationsDoNotCount(t *testing.T) {
	f := newSuite(t, SimpleTerms())
	f.deposit(Mallory, 1)
	before := f.Pool(PoolID)
	f.Give(types.CustodyAddress().String(), 5_000_000)
	f.Give(sdk.AccAddress(types.CustodyAddress()).String(), 1)
	require.Equal(t, before, f.Pool(PoolID))
	require.Equal(t, amount(1_000_000_000_000), f.deposit(Alice, 1_000_000).Shares)
	f.Sound()
}

func TestRoundingNeverPays(t *testing.T) {
	f := newSuite(t, SimpleTerms())
	f.deposit(Alice, 999_983)
	for i := range int64(300) {
		before := f.Balance(Mallory)
		shares := f.deposit(Mallory, 1+i%7).Shares
		third := shares.QuoRaw(3)
		for range 3 {
			_, err := f.Redeem(Mallory, PoolID, third)
			if err != nil {
				require.ErrorIs(t, err, pledgeway.ErrLimit)
			}
		}
		if rest := f.Shares(Mallory, PoolID); rest.IsPositive() {
			_, _ = f.Redeem(Mallory, PoolID, rest)
		}
		require.LessOrEqual(t, f.Balance(Mallory), before)
	}
	f.Sound()
}

func TestForwardPricing(t *testing.T) {
	f := newSuite(t, BasketTerms())
	f.Bank.Give(f.Ctx, Bob, luna(1_000_000))
	f.deposit(Alice, 100_000)
	f.Prices.Set(LUNA, USD, 2, 0, f.Now())
	require.NoError(t, f.trade(usd(40_000), luna(20_000)))

	// A better price is about to be published. The deposit gets that one.
	res := f.deposit(Mallory, 100_000)
	require.True(t, res.Shares.IsZero())
	f.EndBlock(5)
	require.True(t, f.Request(PoolID, res.Request).IsPending(), "settled at a price that was known")
	f.EndBlock(5)
	require.True(t, f.Request(PoolID, res.Request).IsPending())
	f.Prices.Set(LUNA, USD, 4, 0, f.Now())
	f.EndBlock(5)
	r := f.Request(PoolID, res.Request)
	require.Equal(t, types.RequestState_REQUEST_STATE_SETTLED, r.State)
	// The pool is worth 140,000 by then.
	require.InDelta(t, 100_000_000_000.0*100/140, float64(r.Out.Int64()), 1_000_000)
	f.Sound()

	// An exit gets the first price after its notice.
	exit := f.redeem(Mallory, r.Out)
	f.EndBlock(99)
	f.Prices.Set(LUNA, USD, 4, 0, f.Now())
	f.EndBlock(1)
	f.EndBlock(1)
	require.True(t, f.Request(PoolID, exit.Request).IsPending(), "settled at a price from before the notice")
	f.Prices.Set(LUNA, USD, 1, 0, f.Now())
	f.EndBlock(1)
	r = f.Request(PoolID, exit.Request)
	require.Equal(t, types.RequestState_REQUEST_STATE_SETTLED, r.State)
	require.Less(t, r.Paid.Int64(), int64(80_000))
	f.Sound()
	f.Restart()
}

func TestStaleOrBadPriceStopsPricing(t *testing.T) {
	f := newSuite(t, BasketTerms())
	f.Bank.Give(f.Ctx, Bob, luna(1_000_000))
	f.deposit(Alice, 100_000)
	f.Prices.Set(LUNA, USD, 1, 0, f.Now())
	require.NoError(t, f.trade(usd(10_000), luna(10_000)))
	res := f.deposit(Mallory, 1_000)
	set := func(mantissa int64, scale uint32, observed int64) string {
		f.Prices.Set(LUNA, USD, mantissa, scale, observed)
		f.EndBlock(0)
		require.True(t, f.Request(PoolID, res.Request).IsPending())
		return f.Pool(PoolID).Valuation.Reason
	}
	f.EndBlock(100)
	require.Equal(t, "price_stale", f.Pool(PoolID).Valuation.Reason)
	require.Equal(t, "price_stale", set(1, 0, f.Now()+1))
	require.Equal(t, "price_missing", set(0, 0, f.Now()))
	require.Equal(t, "price_missing", set(1, 99, f.Now()))
	f.Refused(pledgeway.ErrHeld, func() error { return f.trade(usd(1), luna(1)) })
	// Whoever does not want to wait can leave with a part of everything.
	shares := f.Shares(Alice, PoolID)
	out, err := f.Msg.RedeemInKind(f.Ctx, &types.MsgRedeemInKind{Owner: Alice, OperationId: "kind", Pool: PoolID, Shares: shares})
	require.NoError(t, err)
	require.Len(t, out.Amounts, 2)
	require.InDelta(t, 90_000, out.Amounts[0].Amount.Int64(), 1)
	require.InDelta(t, 10_000, out.Amounts[1].Amount.Int64(), 1)
	f.Sound()
}

func TestCancelIsNoFreeOption(t *testing.T) {
	f := newSuite(t, BasketTerms())
	f.Bank.Give(f.Ctx, Bob, luna(1_000_000))
	f.deposit(Alice, 100_000)
	f.Prices.Set(LUNA, USD, 1, 0, f.Now())
	require.NoError(t, f.trade(usd(10_000), luna(10_000)))
	res := f.deposit(Mallory, 1_000)
	cancel := func() error {
		_, err := f.Msg.CancelRequest(f.Ctx, &types.MsgCancelRequest{Owner: Mallory, Pool: PoolID, Request: res.Request})
		return err
	}
	f.Refused(pledgeway.ErrUnauthorized, func() error {
		_, err := f.Msg.CancelRequest(f.Ctx, &types.MsgCancelRequest{Owner: Alice, Pool: PoolID, Request: res.Request})
		return err
	})
	f.EndBlock(5)
	f.Prices.Set(LUNA, USD, 3, 0, f.Now())
	f.Refused(pledgeway.ErrState, cancel)
	f.Prices.Set(LUNA, USD, 3, 0, f.Now()-20)
	require.NoError(t, cancel())
	require.EqualValues(t, 10_000_000, f.Balance(Mallory))
	f.Refused(pledgeway.ErrState, cancel)
	f.Sound()
}

// A request that a full block leaves behind has a price as well.
func TestCancelAfterAFullBlock(t *testing.T) {
	f := newSuite(t, BasketTerms())
	f.Bank.Give(f.Ctx, Bob, luna(1_000_000))
	f.deposit(Alice, 100_000)
	f.Prices.Set(LUNA, USD, 1, 0, f.Now())
	require.NoError(t, f.trade(usd(10_000), luna(10_000)))
	params, err := f.Keeper.Params.Get(f.Ctx)
	require.NoError(t, err)
	params.MaxBlockSettlements = 1
	require.NoError(t, f.Keeper.Params.Set(f.Ctx, params))
	f.deposit(Alice, 1_000)
	f.deposit(Alice, 1_000)
	last := f.deposit(Mallory, 1_000)
	f.EndBlock(5)
	f.Prices.Set(LUNA, USD, 1, 0, f.Now())
	f.EndBlock(0)
	require.Zero(t, f.Shares(Mallory, PoolID).Int64())
	f.Refused(pledgeway.ErrState, func() error {
		_, err := f.Msg.CancelRequest(f.Ctx, &types.MsgCancelRequest{Owner: Mallory, Pool: PoolID, Request: last.Request})
		return err
	})
	f.EndBlock(0)
	f.EndBlock(0)
	require.Positive(t, f.Shares(Mallory, PoolID).Int64())
	f.Sound()
}

func TestTradeLimits(t *testing.T) {
	f := newSuite(t, BasketTerms())
	f.Bank.Give(f.Ctx, Bob, luna(100_000_000))
	f.deposit(Alice, 4_000_000)
	f.Prices.Set(LUNA, USD, 25, 1, f.Now())
	f.Refused(pledgeway.ErrLimit, func() error { return f.trade(usd(1_000), luna(395)) })
	require.NoError(t, f.trade(usd(1_000), luna(396)))
	f.Refused(pledgeway.ErrLimit, func() error { return f.trade(luna(200), usd(494)) })
	require.NoError(t, f.trade(luna(200), usd(495)))
	f.Refused(pledgeway.ErrLimit, func() error { return f.trade(usd(998_501), luna(1_000_000)) })
	f.Refused(pledgeway.ErrNotAllowed, func() error { return f.trade(usd(1), usd(1)) })
	f.Refused(pledgeway.ErrNotAllowed, func() error { return f.trade(luna(1), luna(1)) })
	f.Refused(pledgeway.ErrInsufficient, func() error { return f.trade(luna(197), usd(1_000)) })
	f.Refused(pledgeway.ErrUnauthorized, func() error {
		_, err := f.Msg.Trade(f.Ctx, &types.MsgTrade{Manager: Bob, Counterparty: Bob, OperationId: "x", Pool: PoolID, Pay: usd(1), Receive: luna(1)})
		return err
	})
	require.NoError(t, f.trade(usd(998_000), luna(399_200)))
	f.EndBlock(types.SecondsPerDay)
	f.Prices.Set(LUNA, USD, 25, 1, f.Now())
	require.NoError(t, f.trade(usd(1_000_000), luna(400_000)))
	f.EndBlock(types.SecondsPerDay)
	f.Prices.Set(LUNA, USD, 25, 1, f.Now())
	f.Refused(pledgeway.ErrLimit, func() error { return f.trade(usd(10_000), luna(4_000)) })
	f.Sound()
}

func TestLoansEarnAndRepay(t *testing.T) {
	f := newSuite(t, LendingTerms())
	shares := f.deposit(Alice, 1_000_000).Shares
	f.setLine(900_000, types.SecondsPerYear+200)
	f.Refused(pledgeway.ErrState, func() error { return f.draw(1) })
	f.EndBlock(100)
	f.Refused(pledgeway.ErrInsufficient, func() error { return f.draw(800_001) })
	require.NoError(t, f.draw(800_000))
	f.Refused(pledgeway.ErrInsufficient, func() error { return f.draw(1) })
	f.EndBlock(types.SecondsPerYear)
	require.EqualValues(t, 800, f.Pool(PoolID).Rates.UnsubsidizedBps)
	require.Equal(t, amount(1_080_000), f.Pool(PoolID).Valuation.AssetsLow)
	f.Refused(pledgeway.ErrLimit, func() error { return f.repay(880_001) })

	// The exit is paid in part from what there is, and the rest after the loan.
	exit := f.redeem(Alice, shares)
	f.EndBlock(50)
	require.NoError(t, f.repay(1))
	f.EndBlock(49)
	require.True(t, f.Request(PoolID, exit.Request).Out.IsZero())
	f.EndBlock(0)
	f.EndBlock(1)
	r := f.Request(PoolID, exit.Request)
	require.True(t, r.IsPending())
	f.EndBlock(1)
	f.Sound()
	f.Restart()
	f.Sound()
	owed := f.Pool(PoolID).Pool
	line, err := f.Query.Lines(f.Ctx, &types.QueryLinesRequest{Pool: PoolID})
	require.NoError(t, err)
	require.Equal(t, owed.Principal, line.Lines[0].Principal)
	if f.Now() < line.Lines[0].RepayByUnixTime {
		f.Refused(pledgeway.ErrState, func() error { return f.draw(1) })
	}
	require.NoError(t, f.repay(line.Lines[0].Owed().Int64()))
	f.EndBlock(1)
	r = f.Request(PoolID, exit.Request)
	require.Equal(t, types.RequestState_REQUEST_STATE_SETTLED, r.State)
	require.GreaterOrEqual(t, r.Paid.Int64(), int64(1_079_990))
	f.Sound()
}

func TestOverdueLoanStopsPricingUntilWrittenOff(t *testing.T) {
	f := newSuite(t, LendingTerms())
	shares := f.deposit(Alice, 1_000_000).Shares
	f.setLine(500_000, 300)
	f.EndBlock(100)
	require.NoError(t, f.draw(500_000))
	writeOff := func(signer string) error {
		_, err := f.Msg.WriteOff(f.Ctx, &types.MsgWriteOff{Signer: signer, Pool: PoolID, Borrower: Borrower})
		return err
	}
	f.Refused(pledgeway.ErrState, func() error { return writeOff(Manager) })
	f.EndBlock(190)
	// Alice sees that the loan will fail. The notice is longer than what is left.
	exit := f.redeem(Alice, shares)
	f.EndBlock(100)
	f.EndBlock(10)
	require.Equal(t, "loan_overdue", f.Pool(PoolID).Valuation.Reason)
	require.True(t, f.Request(PoolID, exit.Request).Out.IsZero())
	late := f.deposit(Bob, 1_000)
	require.True(t, late.Shares.IsZero())
	f.Refused(pledgeway.ErrUnauthorized, func() error { return writeOff(Bob) })
	f.Refused(pledgeway.ErrState, func() error {
		_, err := f.Msg.SetLine(f.Ctx, &types.MsgSetLine{Manager: Manager, Pool: PoolID, Borrower: Borrower, Ceiling: amount(500_000), RepayByUnixTime: f.Now() + 9_999})
		return err
	})
	f.EndBlock(1_000)
	require.NoError(t, writeOff(Bob))
	f.EndBlock(1)
	r := f.Request(PoolID, exit.Request)
	require.InDelta(t, 500_000, r.Paid.Int64(), 2)
	require.Equal(t, types.RequestState_REQUEST_STATE_SETTLED, f.Request(PoolID, late.Request).State)
	f.Sound()

	// A recovery reaches the shares over time, so a deposit in front of it
	// gains nothing at once.
	in := f.deposit(Mallory, 1_000_000)
	require.NoError(t, f.repay(100_000))
	require.InDelta(t, 1_000_000, f.value(Mallory), 2)
	_ = in
	f.EndBlock(10_000)
	require.Greater(t, f.value(Mallory), int64(1_099_000))
	f.Sound()
	f.Restart()
}

func (f *suite) value(owner string) int64 {
	res, err := f.Query.Shares(f.Ctx, &types.QuerySharesRequest{Pool: PoolID, Owner: owner})
	require.NoError(f, err)
	return res.Value.Int64()
}

func TestFailedPaymentStaysOwed(t *testing.T) {
	f := newSuite(t, LendingTerms())
	shares := f.deposit(Alice, 1_000).Shares
	f.deposit(Bob, 1_000)
	exit := f.redeem(Alice, shares)
	other := f.redeem(Bob, f.Shares(Bob, PoolID))
	f.EndBlock(100)
	f.Bank.Fail = func(_, to string, _ sdk.Coin) error {
		if to == Alice {
			panic("a broken hook")
		}
		return nil
	}
	f.EndBlock(1)
	r := f.Request(PoolID, exit.Request)
	require.Equal(t, types.RequestState_REQUEST_STATE_SETTLED, r.State)
	require.Equal(t, amount(1_000), r.Payable)
	require.Equal(t, amount(1_000), f.Request(PoolID, other.Request).Paid)
	f.Sound()
	f.Restart()
	paid, err := f.Msg.Claim(f.Ctx, &types.MsgClaim{Signer: Bob, Pool: PoolID, Request: exit.Request})
	require.NoError(t, err)
	require.Equal(t, amount(1_000), paid.Paid)
	require.EqualValues(t, 10_000_000, f.Balance(Alice))
	f.Refused(pledgeway.ErrState, func() error {
		_, err := f.Msg.Claim(f.Ctx, &types.MsgClaim{Signer: Bob, Pool: PoolID, Request: exit.Request})
		return err
	})
	f.Sound()
}

func TestSubsidyStopsWithTheReserve(t *testing.T) {
	terms := SimpleTerms()
	terms.SubsidyBps = 1_000
	f := newSuite(t, terms)
	f.deposit(Alice, 1_000_000)
	require.Zero(t, f.Pool(PoolID).Rates.FundedSubsidyBps)
	_, err := f.Msg.FundReserve(f.Ctx, &types.MsgFundReserve{Sponsor: Bob, OperationId: "a", Pool: PoolID, Amount: amount(50_000)})
	require.NoError(t, err)
	rates := f.Pool(PoolID).Rates
	require.EqualValues(t, 1_000, rates.TargetSubsidyBps)
	require.EqualValues(t, 1_000, rates.FundedSubsidyBps)
	require.Zero(t, rates.UnsubsidizedBps)
	require.EqualValues(t, types.SecondsPerYear/2, rates.FundedSeconds)
	f.EndBlock(types.SecondsPerYear / 4)
	require.Equal(t, amount(1_025_000), f.Pool(PoolID).Pool.Cash)
	f.EndBlock(types.SecondsPerYear)
	p := f.Pool(PoolID)
	require.Equal(t, amount(1_050_000), p.Pool.Cash)
	require.True(t, p.Pool.Reserve.IsZero())
	require.Zero(t, p.Rates.FundedSubsidyBps)
	require.EqualValues(t, 1_000, p.Rates.TargetSubsidyBps)
	f.Sound()
}

func TestIssuerCeilings(t *testing.T) {
	f := newSuite(t, SimpleTerms())
	const id = "desk/credit"
	created, err := f.Msg.CreateIssuer(f.Ctx, &types.MsgCreateIssuer{Owner: Manager, Id: id, Ceiling: amount(100)})
	require.NoError(t, err)
	f.Refused(pledgeway.ErrUnauthorized, func() error {
		_, err := f.Msg.CreateIssuer(f.Ctx, &types.MsgCreateIssuer{Owner: Alice, Id: "desk/other", Ceiling: amount(1)})
		return err
	})
	for minter, ceiling := range map[string]int64{Alice: 80, Bob: 80} {
		_, err := f.Msg.SetMinter(f.Ctx, &types.MsgSetMinter{Owner: Manager, Issuer: id, Minter: minter, Ceiling: amount(ceiling)})
		require.NoError(t, err)
	}
	mint := func(minter string, n int64) error {
		_, err := f.Msg.Mint(f.Ctx, &types.MsgMint{Minter: minter, OperationId: f.Op(), Issuer: id, Amount: amount(n)})
		return err
	}
	burn := func(minter string, n int64) error {
		_, err := f.Msg.Burn(f.Ctx, &types.MsgBurn{Minter: minter, OperationId: f.Op(), Issuer: id, Amount: amount(n)})
		return err
	}
	f.Refused(pledgeway.ErrLimit, func() error { return mint(Alice, 81) })
	require.NoError(t, mint(Alice, 80))
	f.Refused(pledgeway.ErrLimit, func() error { return mint(Bob, 21) })
	require.NoError(t, mint(Bob, 20))
	f.Refused(pledgeway.ErrNotFound, func() error { return mint(Mallory, 1) })
	f.Refused(pledgeway.ErrLimit, func() error { return burn(Bob, 21) })
	require.NoError(t, burn(Alice, 30))
	require.Equal(t, amount(70), f.Bank.GetSupply(f.Ctx, created.Denom).Amount)
	f.Sound()
	f.Restart()
	// Coins that the issuer did not make stop it.
	f.Bank.Give(f.Ctx, Mallory, sdk.NewInt64Coin(created.Denom, 1))
	f.Refused(nil, func() error { return mint(Bob, 1) })
	_, broken := f.Keeper.Invariant(f.Ctx)
	require.True(t, broken)
}

func TestCreatePoolNeedsTheNamespace(t *testing.T) {
	f := New(t)
	create := func(manager, id string, terms types.Terms) error {
		_, err := f.Msg.CreatePool(f.Ctx, &types.MsgCreatePool{Manager: manager, Id: id, Terms: terms})
		return err
	}
	f.Refused(pledgeway.ErrUnauthorized, func() error { return create(Alice, PoolID, SimpleTerms()) })
	require.NoError(t, create(Manager, PoolID, SimpleTerms()))
	require.NoError(t, create(Manager, PoolID, SimpleTerms()))
	f.Refused(pledgeway.ErrConflict, func() error { return create(Manager, PoolID, LendingTerms()) })
	bad := LendingTerms()
	bad.ExitDelaySeconds = 0
	f.Refused(nil, func() error { return create(Manager, "desk/two", bad) })
}

func TestOnlyGovernanceChangesParams(t *testing.T) {
	f := New(t)
	params := types.DefaultParams()
	f.Refused(pledgeway.ErrUnauthorized, func() error {
		_, err := f.Msg.UpdateParams(f.Ctx, &types.MsgUpdateParams{Authority: Alice, Params: params})
		return err
	})
	_, err := f.Msg.UpdateParams(f.Ctx, &types.MsgUpdateParams{Authority: Gov, Params: params})
	require.NoError(t, err)
}

// due has a pool of 100,000 LUNA at a price of 3. Alice has 200,000 of it.
// Mallory has the rest in exits whose notice is over, and got all the cash there
// was. Then some more cash arrives.
func due(t *testing.T, cash int64) *suite {
	f := newSuite(t, BasketTerms())
	params, err := f.Keeper.Params.Get(f.Ctx)
	require.NoError(t, err)
	f.Bank.Give(f.Ctx, Bob, luna(1_000_000))
	f.deposit(Alice, 100_000)
	f.deposit(Mallory, 100_000)
	f.Prices.Set(LUNA, USD, 1, 0, f.Now())
	require.NoError(t, f.trade(usd(100_000), luna(100_000)))
	shares := f.Shares(Mallory, PoolID)
	parts := int64(params.MaxOpenRequests)
	for range parts {
		f.redeem(Mallory, shares.QuoRaw(parts))
	}
	f.EndBlock(100)
	f.Prices.Set(LUNA, USD, 3, 0, f.Now())
	f.EndBlock(1)
	require.Zero(t, f.Pool(PoolID).Pool.Cash.Int64())
	if cash > 0 {
		require.NoError(t, f.trade(luna(cash/3), usd(cash)))
	}
	return f
}

func (f *suite) kind(owner, operation string) (cash, held int64) {
	f.Helper()
	res, err := f.Msg.RedeemInKind(f.Ctx, &types.MsgRedeemInKind{Owner: owner, OperationId: operation, Pool: PoolID, Shares: f.Shares(owner, PoolID)})
	require.NoError(f, err)
	for _, c := range res.Amounts {
		if c.Denom == USD {
			cash = c.Amount.Int64()
		} else {
			held = c.Amount.Int64()
		}
	}
	f.Sound()
	return cash, held
}

// Cash that arrives while an exit is due goes to the exit, also when someone
// redeems in kind before the block ends.
func TestDueExitsGetTheCashFirst(t *testing.T) {
	f := due(t, 39_000)
	had := f.Balance(Mallory)
	cash, held := f.kind(Alice, "kind")
	require.Zero(t, cash)
	require.InDelta(t, 66_667, held, 2)
	require.InDelta(t, 39_000, f.Balance(Mallory)-had, 1)
}

// However many exits someone leaves in the queue, the others can go, with and
// without a price, and get their part.
func TestDueExitsBlockNobody(t *testing.T) {
	for name, outage := range map[string]bool{"no cash": false, "no price": true} {
		t.Run(name, func(t *testing.T) {
			f := due(t, 0)
			if outage {
				f.EndBlock(10_000)
			}
			require.True(t, exitDue(f))
			cash, held := f.kind(Alice, "kind")
			require.Zero(t, cash)
			require.InDelta(t, 66_667, held, 2)
		})
	}
}

// Without a price nobody knows what an exit is owed in cash. Both get the same
// part of everything, whoever goes first.
func TestInKindAndExitInEitherOrder(t *testing.T) {
	const cash = 60_000
	start := func() *suite {
		f := newSuite(t, BasketTerms())
		f.Bank.Give(f.Ctx, Bob, luna(1_000_000))
		f.deposit(Alice, 100_000)
		f.deposit(Mallory, 100_000)
		f.Prices.Set(LUNA, USD, 1, 0, f.Now())
		require.NoError(t, f.trade(usd(200_000-cash-50_000), luna(90_000)))
		f.redeem(Mallory, f.Shares(Mallory, PoolID))
		f.EndBlock(10_000)
		require.True(t, exitDue(f))
		return f
	}
	for _, price := range []int64{1, 3} {
		var worth [2]map[string]int64
		for i, order := range [2][]string{{Alice, Mallory}, {Mallory, Alice}} {
			f := start()
			before := map[string]int64{Alice: f.Balance(Alice), Mallory: f.Balance(Mallory)}
			held := map[string]int64{}
			for _, who := range order {
				if who == Alice {
					_, held[Alice] = f.kind(Alice, "kind")
					continue
				}
				f.Prices.Set(LUNA, USD, price, 0, f.Now())
				f.EndBlock(1)
				f.Sound()
			}
			worth[i] = map[string]int64{Alice: f.Balance(Alice) - before[Alice] + price*held[Alice]}
			left, err := f.Query.Requests(f.Ctx, &types.QueryRequestsRequest{Pool: PoolID})
			require.NoError(t, err)
			waiting := zeroInt
			for _, r := range left.Requests {
				if r.IsPending() {
					waiting = waiting.Add(r.Remaining)
				}
			}
			p := f.Pool(PoolID).Pool
			assets := p.Cash.Add(p.Holdings[0].Amount.MulRaw(price))
			worth[i][Mallory] = f.Balance(Mallory) - before[Mallory] + waiting.Mul(assets).Quo(p.TotalShares.Add(types.VirtualShares)).Int64()
		}
		all := int64(110_000 + 90_000*price)
		for who := range worth[0] {
			require.InDelta(t, all/2, worth[0][who], 8, "%s at %d", who, price)
			require.InDelta(t, all/2, worth[1][who], 8, "%s at %d", who, price)
		}
	}
}
