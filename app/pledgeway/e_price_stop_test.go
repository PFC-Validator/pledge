package pledgeway_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	lend "github.com/terra-money/core/v2/x/marketrisk/types"
	perps "github.com/terra-money/core/v2/x/perpetuals/types"
	"github.com/terra-money/core/v2/x/voteext/voteexttest"
)

// Three of ten validators stay away while honest quotes are apart. Every block
// has a price that counts, and it is between the quotes.
func TestEAbsentValidatorsStopNothing(t *testing.T) {
	const price = 400_000
	for _, apart := range []int64{0, 60, 300} {
		powers := make([]int64, 10)
		for i := range powers {
			powers[i] = 10
		}
		n := eOracles(t, powers, eFeed(), eSource())
		low := int64(price - price*apart/10_000)
		for h := int64(1); h <= 40; h++ {
			votes := make([]eVote, len(powers))
			for i := range votes {
				votes[i] = eVote{price, voteexttest.Time(h).Unix(), 10}
				if i < 2 {
					votes[i].value = low
				}
			}
			eSign(n, votes)
			for i := 7; i < 10; i++ {
				n.Validators[i].Absent = h > 3 && h < 30
			}
			n.Next()
			if h > 1 {
				require.Equal(t, h, eStored(t, n).AppliedHeight)
				require.GreaterOrEqual(t, eUsed(t, n), low)
				require.LessOrEqual(t, eUsed(t, n), int64(price))
			}
		}
	}
}

// Without a price, people can make a position safer, and nothing else.
func TestEWithoutAPrice(t *testing.T) {
	w := dNew(t)
	w.perp("acme/gold", dGold, 50_000_000)
	for _, name := range []string{"alice", "bob", "carol"} {
		w.margin(name, "acme/gold", 20_000_000)
	}
	require.NoError(t, w.trade("alice", "bob", "acme/gold", 1_000, 10_000))
	w.lending("owner", "acme/loans", dSilver, 50_000_000)
	w.loan("dave", "acme/loans", 100_000, 5_000_000)
	w.NextBlock(21)
	for _, c := range []struct {
		what string
		err  error
		can  bool
	}{
		{"add margin", w.send(&perps.MsgDeposit{Payer: w.who("alice"), OperationId: w.op(), Market: "acme/gold", Trader: w.who("alice"), Amount: dn(100)}, nil), true},
		{"add collateral", w.send(&lend.MsgDepositCollateral{Payer: w.who("dave"), OperationId: w.op(), Market: "acme/loans", Borrower: w.who("dave"), Amount: dn(100)}, nil), true},
		{"repay", w.send(&lend.MsgRepay{Payer: w.who("dave"), OperationId: w.op(), Market: "acme/loans", Borrower: w.who("dave"), Amount: dn(1_000)}, nil), true},
		{"borrow", w.send(&lend.MsgBorrow{Borrower: w.who("dave"), OperationId: w.op(), Market: "acme/loans", Amount: dn(1_000)}, nil), false},
		{"withdraw margin", w.send(&perps.MsgWithdraw{Trader: w.who("alice"), OperationId: w.op(), Market: "acme/gold", Amount: dn(1_000)}, nil), false},
		{"withdraw collateral", w.send(&lend.MsgWithdrawCollateral{Borrower: w.who("dave"), OperationId: w.op(), Market: "acme/loans", Amount: dn(10)}, nil), false},
		{"close against a new trader", w.trade("carol", "alice", "acme/gold", 500, 10_000), false},
		{"close against one who closes too", w.trade("bob", "alice", "acme/gold", 500, 10_000), true},
	} {
		require.Equal(t, c.can, c.err == nil, "%s: %v", c.what, c.err)
	}
}
