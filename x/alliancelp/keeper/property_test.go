package keeper_test

import (
	"errors"
	"fmt"
	"math/rand"
	"os"
	"strconv"
	"testing"

	"cosmossdk.io/collections"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/alliancelp/types"
	"github.com/terra-money/core/v2/x/pledgeway/expected"

	"github.com/terra-money/core/v2/x/alliancelp/testutil"
)

// steps is the length of a random run. LIQUIDITY_STEPS makes it longer.
func steps(short int) int {
	if n, err := strconv.Atoi(os.Getenv("LIQUIDITY_STEPS")); err == nil {
		return n
	}
	return short
}

// model is the account as whole numbers, kept from what each call says it did.
type model struct {
	idle, funded, returned, gifts, treasury, incentive map[string]int64
	pending                                            map[string]int64
	shares                                             int64
}

func newModel() *model {
	m := &model{}
	for _, p := range []*map[string]int64{&m.idle, &m.funded, &m.returned, &m.gifts, &m.treasury, &m.incentive, &m.pending} {
		*p = map[string]int64{}
	}
	return m
}

func (m *model) harvest(old, h types.Harvest) {
	for _, l := range []struct {
		was, is types.Leg
		to      map[string]int64
	}{{old.Treasury, h.Treasury, m.treasury}, {old.Retained, h.Retained, m.idle}, {old.Incentive, h.Incentive, m.incentive}} {
		n := l.is.Amount.Int64()
		switch {
		case l.is.State == types.LegState_LEG_STATE_PENDING && l.was.State == types.LegState_LEG_STATE_UNSPECIFIED:
			m.pending[h.Denom] += n
		case l.is.State == types.LegState_LEG_STATE_SETTLED && l.was.State == types.LegState_LEG_STATE_UNSPECIFIED:
			l.to[h.Denom] += n
		case l.is.State == types.LegState_LEG_STATE_SETTLED && l.was.State == types.LegState_LEG_STATE_PENDING:
			m.pending[h.Denom] -= n
			l.to[h.Denom] += n
		}
	}
}

func TestBookConservesUnderRandomOperations(t *testing.T) {
	for _, mode := range []types.FeeMode{claimable, embedded, none} {
		for seed := int64(1); seed <= 4; seed++ {
			t.Run(fmt.Sprintf("%s/%d", mode, seed), func(t *testing.T) { runBook(t, mode, seed, steps(1_500)) })
		}
	}
}

func runBook(t *testing.T, mode types.FeeMode, seed int64, n int) {
	f, r, m := newFixture(t, mode), rand.New(rand.NewSource(seed)), newModel()
	require.NoError(t, testutil.SetRules(f.ctx, f.policy, testutil.Rules(account, owner, manager, []string{expected.ActionConvert}, map[string][2]int64{"uaa": {100_000, 50}, "ubb": {100_000, 50}})))
	m.idle["uaa"], m.idle["ubb"] = 100_000, 400_000
	m.funded["uaa"], m.funded["ubb"] = 100_000, 400_000
	supply := map[string]sdkmath.Int{"uaa": f.bank.Supply(f.ctx, "uaa"), "ubb": f.bank.Supply(f.ctx, "ubb")}
	denom := func() string { return []string{"uaa", "ubb"}[r.Intn(2)] }
	done := map[string]int{}
	var harvests []types.Harvest
	refuse := errors.New("refused at random")

	for i := range n {
		f.ctx = f.ctx.WithBlockHeight(f.ctx.BlockHeight() + r.Int63n(3))
		// Now and then a destination, the pool or the incentive module fails.
		f.bank.Refuse, f.incentives.fail = nil, nil
		switch r.Intn(12) {
		case 0:
			f.incentives.fail = refuse
		case 1:
			f.bank.Refuse = func(_, to sdk.AccAddress, _ sdk.Coins) error {
				if to.String() == treasury {
					return refuse
				}
				return nil
			}
		case 2:
			f.bank.Refuse = func(sdk.AccAddress, sdk.AccAddress, sdk.Coins) error { return refuse }
		case 3:
			f.failClaim(func() error { return refuse })
		}
		op, err := "", error(nil)
		switch k := r.Intn(20); {
		case k < 3:
			op = "provide"
			var lot types.Lot
			lot, err = f.k.Provide(f.ctx, f.move(book), sdk.NewCoins(sdk.NewInt64Coin("uaa", 1+r.Int63n(20_000)), sdk.NewInt64Coin("ubb", 1+r.Int63n(80_000))))
			if err == nil {
				for _, c := range lot.Provided {
					m.idle[c.Denom] -= c.Amount.Int64()
				}
				m.shares += lot.InitialShares.Int64()
			}
		case k < 5:
			op = "withdraw"
			shares := 1 + r.Int63n(m.shares+2)
			var got sdk.Coins
			next := f.nextHarvest()
			got, err = f.k.Withdraw(f.ctx, account, book, sdkmath.NewInt(shares))
			for ; next < f.nextHarvest(); next++ {
				h, err := f.k.Harvests.Get(f.ctx, collections.Join(account, next))
				require.NoError(t, err)
				m.harvest(types.Harvest{}, h)
				harvests = append(harvests, h)
				done["harvest on withdrawal"]++
			}
			if err == nil {
				if f.pos().FeesOwed {
					done["fees left behind"]++
				} else {
					require.Equal(t, [2]int64{}, f.uncollected())
				}
				for _, c := range got {
					m.idle[c.Denom] += c.Amount.Int64()
				}
				m.shares -= shares
			}
		case k < 8:
			op = "collect"
			before, lots := f.pos().Shares.Int64(), f.lots()
			var got []types.Harvest
			got, err = f.k.Collect(f.ctx, account, book)
			for _, h := range got {
				m.harvest(types.Harvest{}, h)
			}
			harvests = append(harvests, got...)
			if err == nil {
				m.shares += f.pos().Shares.Int64() - before
				require.True(t, len(got) > 0 || f.pos().Shares.Int64() == before, "shares were burned for nothing")
				f.capitalIsCovered(lots)
			}
		case k < 12:
			op = "trade"
			_, err = f.msg.SimulatedSwap(f.ctx, &types.MsgSimulatedSwap{Trader: trader, Pool: "book", Input: sdk.NewInt64Coin(denom(), 1+r.Int63n(200_000)), MinOutput: sdkmath.OneInt()})
		case k == 12:
			op = "settle"
			if len(harvests) == 0 {
				continue
			}
			j := r.Intn(len(harvests))
			var res *types.MsgSettleHarvestResponse
			res, err = f.msg.SettleHarvest(f.ctx, &types.MsgSettleHarvest{Signer: stranger, Account: account, Sequence: harvests[j].Sequence})
			if err == nil {
				m.harvest(harvests[j], res.Harvest)
				harvests[j] = res.Harvest
			}
		case k == 13:
			op = "convert"
			in := sdk.NewInt64Coin(denom(), 1+r.Int63n(2_000))
			out := map[string]string{"uaa": "ubb", "ubb": "uaa"}[in.Denom]
			var got sdk.Coin
			got, err = f.k.Convert(f.ctx, f.move(book), in, out)
			if err == nil {
				m.idle[in.Denom] -= in.Amount.Int64()
				m.idle[out] += got.Amount.Int64()
			}
		case k == 14:
			op = "fund"
			c := sdk.NewInt64Coin(denom(), 1+r.Int63n(5_000))
			_, err = f.msg.Fund(f.ctx, &types.MsgFund{Funder: funder, OperationId: f.op(), Account: account, Amount: sdk.NewCoins(c)})
			if err == nil {
				m.idle[c.Denom] += c.Amount.Int64()
				m.funded[c.Denom] += c.Amount.Int64()
			}
		case k == 15:
			op = "return"
			d := denom()
			var res *types.MsgReturnResponse
			if r.Intn(8) > 0 {
				continue
			}
			res, err = f.msg.Return(f.ctx, &types.MsgReturn{Signer: admin, Account: account, Denom: d})
			if err == nil {
				m.idle[d] -= res.Amount.Int64()
				m.treasury[d] += res.Amount.Int64()
			}
		case k == 16:
			op = "gift"
			c := sdk.NewInt64Coin(denom(), 1+r.Int63n(100))
			f.bank.Refuse = nil
			require.NoError(t, f.bank.SendCoins(f.ctx, sdk.MustAccAddressFromBech32(stranger), types.CustodyAddress(account), sdk.NewCoins(c)))
			m.gifts[c.Denom] += c.Amount.Int64()
		case k == 17:
			op = "sweep"
			d := denom()
			var res *types.MsgSweepUnrecognizedResponse
			res, err = f.msg.SweepUnrecognized(f.ctx, &types.MsgSweepUnrecognized{Signer: admin, Account: account, Denom: d})
			if err == nil {
				require.Equal(t, m.gifts[d], res.Amount.Int64())
				m.treasury[d] += res.Amount.Int64()
				m.gifts[d] = 0
			}
		case k == 18:
			op = "terms"
			err = f.k.SetTerms(f.ctx, account, []types.Terms{returnAll(), splitTerms()}[r.Intn(2)])
		default:
			op = "reimport"
			if r.Intn(n/75) > 0 {
				continue
			}
			f.reimport()
		}
		if err != nil {
			op += " refused"
		}
		done[op]++

		for d, total := range supply {
			b := f.balance(d)
			require.Equal(t, m.idle[d], b.Idle.Int64(), "%d %s idle %s", i, op, d)
			require.Equal(t, m.pending[d], b.Pending.Int64(), "%d %s pending %s", i, op, d)
			require.Equal(t, m.funded[d], b.Funded.Int64())
			require.Equal(t, m.idle[d]+m.pending[d]+m.gifts[d], f.held(types.CustodyAddress(account).String(), d), "%d %s custody %s", i, op, d)
			require.Equal(t, m.treasury[d], f.held(treasury, d), "%d %s treasury %s", i, op, d)
			require.Equal(t, m.incentive[d], f.held(incentiveAddress.String(), d), "%d %s incentive %s", i, op, d)
			require.True(t, total.Equal(f.bank.Supply(f.ctx, d)))
		}
		require.Equal(t, m.shares, f.pos().Shares.Int64())
		if i%(n/60) == 0 {
			f.sound()
		}
	}
	f.sound()
	t.Log(done)
	for _, op := range []string{"provide", "withdraw", "collect", "trade", "convert", "fund", "gift", "sweep", "terms", "collect refused", "provide refused"} {
		require.True(t, done[op] > 0 || op == "collect refused" && mode == none, op)
	}
	for _, op := range []string{"harvest on withdrawal", "fees left behind"} {
		require.Equal(t, mode == claimable, done[op] > 0, op)
	}

	// Whatever happened, all of it comes home.
	f.bank.Refuse, f.incentives.fail = nil, nil
	f.ok(f.msg.WindDown(f.ctx, &types.MsgWindDown{Signer: owner, Account: account}))
	next := f.nextHarvest()
	if p := f.pos(); p.Shares.IsPositive() || p.FeesOwed {
		f.ok(f.msg.Unwind(f.ctx, &types.MsgUnwind{Signer: stranger, Account: account, Venue: book}))
	}
	require.Equal(t, [2]int64{}, f.uncollected())
	require.False(t, f.pos().FeesOwed)
	for ; next < f.nextHarvest(); next++ {
		harvests = append(harvests, types.Harvest{Sequence: next})
	}
	for _, h := range harvests {
		f.ok(f.msg.SettleHarvest(f.ctx, &types.MsgSettleHarvest{Signer: stranger, Account: account, Sequence: h.Sequence}))
	}
	for d := range supply {
		if f.balance(d).Idle.IsPositive() {
			f.ok(f.msg.Return(f.ctx, &types.MsgReturn{Signer: stranger, Account: account, Denom: d}))
		}
		require.True(t, f.balance(d).Idle.IsZero() && f.balance(d).Pending.IsZero())
		require.Equal(t, m.gifts[d], f.held(types.CustodyAddress(account).String(), d))
	}
}

func (f *fixture) lots() []types.Lot {
	f.Helper()
	g, err := f.k.ExportGenesis(f.ctx)
	require.NoError(f, err)
	return g.Lots
}

// capitalIsCovered checks after a harvest that every lot that gave up shares
// is still worth its protected capital.
func (f *fixture) capitalIsCovered(before []types.Lot) {
	f.Helper()
	pool, err := f.k.GetPool(f.ctx, book)
	require.NoError(f, err)
	invariant := sdkmath.NewIntFromBigInt(types.Invariant(pool.Reserves[0].Amount, pool.Reserves[1].Amount))
	for i, l := range f.lots() {
		require.True(f, l.Protected.Equal(before[i].Protected), "a harvest lowered the protection")
		if l.Shares.LT(before[i].Shares) {
			require.True(f, l.Shares.Mul(invariant).Quo(pool.Shares).GTE(l.Protected), "lot %d gave up capital", l.Lot)
		}
	}
}
