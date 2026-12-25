package keeper_test

import (
	"errors"
	"math/big"
	"math/rand"
	"testing"

	"cosmossdk.io/collections"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/query"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/stretchr/testify/require"

	collateral "github.com/terra-money/core/v2/x/collateral/types"
	"github.com/terra-money/core/v2/x/vaults/types"
	. "github.com/terra-money/core/v2/x/vaults/vaultstest"
)

// TestRandomHistory drives every message through the real custody and policy
// keepers. After each block all records must agree, no coin may appear or be
// lost, and a refused message must leave nothing behind. Every so often the
// chain is exported and starts again from that.
func TestRandomHistory(t *testing.T) {
	runs, blocks := int64(10), 300
	if testing.Short() {
		runs = 2
	}
	settled := map[string]int{}
	for seed := range runs {
		history(t, rand.New(rand.NewSource(seed)), blocks, settled)
	}
	for _, name := range []string{"deposit", "redeem", "kind", "kind past a due exit", "cancel", "claim", "line", "draw", "repay", "writeoff", "trade", "fund"} {
		require.Positive(t, settled[name], "%s never succeeded", name)
	}
	t.Log(settled)
}

func history(t *testing.T, r *rand.Rand, blocks int, settled map[string]int) {
	terms := types.Terms{
		Denom: USD, MaxAssets: amount(1_000_000_000), MinDeposit: amount(1 + r.Int63n(20)), ExitDelaySeconds: 1 + r.Int63n(60),
		Holdings:      []types.HoldingTerms{{Denom: LUNA, MaxWeightBps: 6_000, MaxPriceAgeSeconds: 1 + r.Int63n(100)}},
		MaxDailyTrade: amount(10_000_000), MaxSlippageBps: 200, MaxUtilizationBps: 7_000, RateBps: uint32(r.Intn(50_000)),
		SubsidyBps: uint32(r.Intn(10_000)), GraceSeconds: r.Int63n(50), RecoverySeconds: 1 + r.Int63n(1_000),
	}
	f := &suite{New(t)}
	f.Create(PoolID, terms)
	people := []string{Alice, Bob, Mallory, Borrower}
	for _, a := range people {
		f.Give(a, 10_000_000)
		f.Bank.Give(f.Ctx, a, luna(10_000_000))
	}
	f.Prices.Set(LUNA, USD, 100, 2, f.Now())
	failing := false
	f.Bank.Fail = nil
	setFail := func() {
		f.Bank.Fail = nil
		if failing {
			f.Bank.Fail = func(_, to string, _ sdk.Coin) error {
				if to == Mallory {
					return errors.New("refused")
				}
				return nil
			}
		}
	}
	for block := range blocks {
		for range r.Intn(5) {
			who := people[r.Intn(len(people))]
			n := 1 + r.Int63n(1+r.Int63n(200_000))
			// Comparing every store is slow, so only some refusals are.
			var before []string
			if r.Intn(6) == 0 {
				before = f.Dump()
			}
			op := f.Op()
			var err error
			var name string
			switch r.Intn(14) {
			case 0, 1, 2:
				name = "deposit"
				_, err = f.Deposit(who, PoolID, n)
			case 3, 4:
				name = "redeem"
				if s := f.Shares(who, PoolID); s.IsPositive() {
					_, err = f.Redeem(who, PoolID, sdkmath.NewIntFromBigInt(new(big.Int).Rand(r, s.BigInt())).AddRaw(1))
				}
			case 5:
				name = "kind"
				shares, old, due := f.Shares(who, PoolID).QuoRaw(3), f.Pool(PoolID).Pool, exitDue(f)
				var res *types.MsgRedeemInKindResponse
				if res, err = f.Msg.RedeemInKind(f.Ctx, &types.MsgRedeemInKind{Owner: who, OperationId: op, Pool: PoolID, Shares: shares}); err == nil {
					if exactPart(f, old, shares, res.Amounts) && due {
						settled["kind past a due exit"]++
					}
				}
			case 6:
				name = "cancel"
				last := f.Pool(PoolID).Pool.LastRequest
				id := uint64(1 + r.Int63n(1+int64(last)))
				if r.Intn(2) == 0 {
					// Most old requests are settled, so look at the new ones.
					id = max(last, 3) - uint64(r.Intn(3))
				}
				_, err = f.Msg.CancelRequest(f.Ctx, &types.MsgCancelRequest{Owner: who, Pool: PoolID, Request: id})
			case 7:
				name = "claim"
				_, err = f.Msg.Claim(f.Ctx, &types.MsgClaim{Signer: who, Pool: PoolID, Request: uint64(1 + r.Int63n(1+int64(f.Pool(PoolID).Pool.LastRequest)))})
			case 8:
				name = "line"
				_, err = f.Msg.SetLine(f.Ctx, &types.MsgSetLine{
					Manager: Manager, Pool: PoolID, Borrower: people[2+r.Intn(2)], Ceiling: amount(r.Int63n(300_000)), RepayByUnixTime: f.Now() + r.Int63n(400),
				})
			case 9:
				name = "draw"
				_, err = f.Msg.Draw(f.Ctx, &types.MsgDraw{Borrower: people[2+r.Intn(2)], OperationId: op, Pool: PoolID, Amount: amount(n)})
			case 10, 11:
				name = "repay"
				borrower := people[2+r.Intn(2)]
				lines, qerr := f.Query.Lines(f.Ctx, &types.QueryLinesRequest{Pool: PoolID})
				require.NoError(t, qerr)
				for _, l := range lines.Lines {
					if owed := l.Owed().Add(l.WrittenOff).Int64(); l.Borrower == borrower && r.Intn(2) == 0 && owed > 0 {
						n = owed
					}
				}
				_, err = f.Msg.Repay(f.Ctx, &types.MsgRepay{Payer: who, OperationId: op, Pool: PoolID, Borrower: borrower, Amount: amount(n)})
			case 12:
				name = "writeoff"
				_, err = f.Msg.WriteOff(f.Ctx, &types.MsgWriteOff{Signer: []string{who, Manager}[r.Intn(2)], Pool: PoolID, Borrower: people[2+r.Intn(2)]})
				if r.Intn(2) == 0 {
					name = "fund"
					_, err = f.Msg.FundReserve(f.Ctx, &types.MsgFundReserve{Sponsor: who, OperationId: op, Pool: PoolID, Amount: amount(1 + n/50)})
					before = nil
				}
			case 13:
				name = "trade"
				price, _ := f.Prices.ReferencePrice(f.Ctx, LUNA, USD)
				worth := n * price.Mantissa.Int64() / 100
				pay, receive := usd(1+worth), luna(n)
				if r.Intn(2) == 0 {
					pay, receive = luna(n), usd(1+worth)
				}
				_, err = f.Msg.Trade(f.Ctx, &types.MsgTrade{Manager: Manager, Counterparty: who, OperationId: op, Pool: PoolID, Pay: pay, Receive: receive})
			}
			if err == nil {
				settled[name]++
			} else if before != nil {
				require.Equal(t, before, f.Dump(), "%s failed with %v and left writes", name, err)
			}
		}
		if r.Intn(20) == 0 {
			failing = !failing
			setFail()
		}
		if r.Intn(3) > 0 {
			f.Prices.Set(LUNA, USD, 20+r.Int63n(300), 2, f.Now())
		}
		f.EndBlock(r.Int63n(40))
		f.Sound()
		conserved(f, people)
		if block%100 == 99 {
			f.Restart()
			setFail()
			f.Sound()
		}
	}
	unwind(f, people)
}

// exitDue reports whether an exit waits although its notice is over.
func exitDue(f *suite) (due bool) {
	require.NoError(f, f.Keeper.Requests.Walk(f.Ctx, nil, func(_ collections.Pair[string, uint64], r types.Request) (bool, error) {
		due = r.IsPending() && r.Kind == types.RequestKind_REQUEST_KIND_EXIT && r.DueUnixTime <= f.Now()
		return due, nil
	}))
	return due
}

// exactPart requires that a payment in kind was the shares' part of each asset
// to the last unit. It reports false when requests were settled before it.
func exactPart(f *suite, old types.Pool, shares sdkmath.Int, paid []sdk.Coin) bool {
	f.Helper()
	p := f.Pool(PoolID).Pool
	if !p.TotalShares.Equal(old.TotalShares.Sub(shares)) || !p.PendingDeposits.Equal(old.PendingDeposits) || !p.Payable.Equal(old.Payable) {
		return false
	}
	cash, held := zeroInt, zeroInt
	for _, c := range paid {
		if c.Denom == USD {
			cash = c.Amount
		} else {
			held = c.Amount
		}
	}
	all := old.TotalShares.Add(types.VirtualShares)
	require.Equal(f, old.Cash.Mul(shares).Quo(all).String(), cash.String())
	require.Equal(f, old.Holdings[0].Amount.Mul(shares).Quo(all).String(), held.String())
	require.Equal(f, old.Cash.Sub(cash).String(), p.Cash.String())
	require.Equal(f, old.Holdings[0].Amount.Sub(held).String(), p.Holdings[0].Amount.String())
	return true
}

var zeroInt = sdkmath.ZeroInt()

func conserved(f *suite, people []string) {
	f.Helper()
	for denom, total := range map[string]int64{USD: 40_000_000, LUNA: 40_000_000} {
		sum := f.Bank.Amount(f.Ctx, authtypes.NewModuleAddress(collateral.ModuleName).String(), denom)
		require.Equal(f, f.Pool(PoolID).Pool.Held(denom).String(), sum.String())
		for _, a := range people {
			sum = sum.Add(f.Bank.Amount(f.Ctx, a, denom))
		}
		require.EqualValues(f, total, sum.Int64())
	}
}

// unwind pays every debt, sells what is held and lets everyone leave. All
// that may stay behind is what rounding and the virtual shares kept.
func unwind(f *suite, people []string) {
	f.Bank.Fail = nil
	p := f.Pool(PoolID).Pool
	lines, err := f.Query.Lines(f.Ctx, &types.QueryLinesRequest{Pool: PoolID})
	require.NoError(f, err)
	for _, l := range lines.Lines {
		if owed := l.Owed().Add(l.WrittenOff); owed.IsPositive() {
			_, err := f.Msg.Repay(f.Ctx, &types.MsgRepay{Payer: Alice, OperationId: f.Op(), Pool: PoolID, Borrower: l.Borrower, Amount: owed})
			require.NoError(f, err)
		}
	}
	f.EndBlock(200_000)
	f.Prices.Set(LUNA, USD, 100, 2, f.Now())
	if held := p.Holdings[0].Amount; held.IsPositive() {
		require.NoError(f, f.trade(sdk.NewCoin(LUNA, held), sdk.NewCoin(USD, held)))
	}
	for range 5 {
		f.EndBlock(100)
	}
	claimAll(f)
	for _, a := range people {
		res, err := f.Query.Shares(f.Ctx, &types.QuerySharesRequest{Pool: PoolID, Owner: a})
		require.NoError(f, err)
		if free := res.Shares.Amount.Sub(res.Shares.Locked); free.IsPositive() {
			_, err := f.Redeem(a, PoolID, free)
			require.NoError(f, err)
		}
	}
	for range 10 {
		f.EndBlock(100)
	}
	claimAll(f)
	f.Sound()
	conserved(f, people)
	left := f.Pool(PoolID).Pool
	require.True(f, left.TotalShares.LT(amount(5_000_000)), "%s shares are left", left.TotalShares)
	require.True(f, left.Payable.IsZero() && left.PendingDeposits.IsZero())
}

// claimAll pays what is owed and requires that nothing waits.
func claimAll(f *suite) {
	open, err := f.Query.Requests(f.Ctx, &types.QueryRequestsRequest{Pool: PoolID})
	require.NoError(f, err)
	for page := open; ; {
		for _, r := range page.Requests {
			require.False(f, r.IsPending(), "request %d never settled", r.Id)
			if r.Payable.IsPositive() {
				_, err := f.Msg.Claim(f.Ctx, &types.MsgClaim{Signer: Alice, Pool: PoolID, Request: r.Id})
				require.NoError(f, err)
			}
		}
		if len(page.Pagination.NextKey) == 0 {
			break
		}
		page, err = f.Query.Requests(f.Ctx, &types.QueryRequestsRequest{Pool: PoolID, Pagination: &query.PageRequest{Key: page.Pagination.NextKey}})
		require.NoError(f, err)
	}
}

// TestAgainstReference repeats deposits and exits of a pool without loans and
// prices in a second implementation that shares no code with the first.
func TestAgainstReference(t *testing.T) {
	r := rand.New(rand.NewSource(7))
	f := newSuite(t, SimpleTerms())
	cash, total := new(big.Int), new(big.Int)
	shares, balance := map[string]*big.Int{}, map[string]int64{}
	people := []string{Alice, Bob, Mallory}
	for _, a := range people {
		shares[a], balance[a] = new(big.Int), 10_000_000
	}
	for range 3_000 {
		a := people[r.Intn(len(people))]
		tv := new(big.Int).Add(total, big.NewInt(1_000_000))
		cv := new(big.Int).Add(cash, big.NewInt(1))
		if r.Intn(2) == 0 {
			n := 1 + r.Int63n(1+r.Int63n(1_000_000))
			want := new(big.Int).Mul(big.NewInt(n), tv)
			want.Quo(want, cv)
			res, err := f.Deposit(a, PoolID, n)
			if n > balance[a] || want.Sign() == 0 {
				require.Error(t, err)
				continue
			}
			require.NoError(t, err)
			require.Equal(t, want.String(), res.Shares.String())
			cash.Add(cash, big.NewInt(n))
			total.Add(total, want)
			shares[a].Add(shares[a], want)
			balance[a] -= n
		} else if shares[a].Sign() > 0 {
			s := new(big.Int).Rand(r, shares[a])
			s.Add(s, big.NewInt(1))
			want := new(big.Int).Mul(s, cv)
			want.Quo(want, tv)
			res, err := f.Redeem(a, PoolID, sdkmath.NewIntFromBigInt(s))
			if want.Sign() == 0 {
				require.Error(t, err)
				continue
			}
			require.NoError(t, err)
			require.Equal(t, want.String(), res.Amount.String())
			cash.Sub(cash, want)
			total.Sub(total, s)
			shares[a].Sub(shares[a], s)
			balance[a] += want.Int64()
		}
		require.Equal(t, balance[a], f.Balance(a))
		require.Equal(t, shares[a].String(), f.Shares(a, PoolID).String())
	}
	require.Equal(t, cash.String(), f.Pool(PoolID).Pool.Cash.String())
	f.Sound()
}
