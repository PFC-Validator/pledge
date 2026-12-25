package pledgeway_test

import (
	"flag"
	"fmt"
	"math/rand"
	"sort"
	"strconv"
	"testing"
	"time"

	"cosmossdk.io/collections"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/stretchr/testify/require"

	incentives "github.com/terra-money/core/v2/x/incentives/types"
	queue "github.com/terra-money/core/v2/x/liquidationqueue/types"
	spot "github.com/terra-money/core/v2/x/marketexecution/types"
	lend "github.com/terra-money/core/v2/x/marketrisk/types"
	perps "github.com/terra-money/core/v2/x/perpetuals/types"
	"github.com/terra-money/core/v2/x/pledgeway/market"
	poolguard "github.com/terra-money/core/v2/x/poolguard/types"
	vaults "github.com/terra-money/core/v2/x/vaults/types"
)

var (
	dSeed  = flag.Int64("d.seed", 1, "the first seed of the mixed runs")
	dRuns  = flag.Int("d.runs", 4, "how many mixed runs")
	dSteps = flag.Int("d.steps", 500, "the steps of a mixed run")
)

// dWorth is what a bid could take back when it was last seen.
type dWorth struct {
	unspent, returned sdkmath.Int
	fills             int
}

// fair makes sure that no bid loses its money to other bids: only a sale or
// its bidder may lower what it can take back.
func (m *dMixed) fair(when string) {
	k, now := m.App.Keepers.LiquidationQueueKeeper, map[string]dWorth{}
	fills := map[string]int{}
	require.NoError(m.t, k.Fills.Walk(m.Ctx, nil, func(_ collections.Pair[string, string], f queue.Fill) (bool, error) {
		fills[f.Queue]++
		return false, nil
	}))
	bids, err := market.Values(m.Ctx, k.Bids)
	require.NoError(m.t, err)
	for _, b := range bids {
		if !b.Shares.IsPositive() {
			continue
		}
		r, err := k.Rounds.Get(m.Ctx, collections.Join3(b.Queue, b.Slot, b.Round))
		require.NoError(m.t, err)
		id := b.Queue + "/" + strconv.FormatUint(b.Id, 10)
		w := dWorth{r.Unspent(b.Shares), b.Returned, fills[b.Queue]}
		if old, seen := m.worth[id]; seen && old.fills == w.fills && old.returned.Equal(w.returned) {
			require.True(m.t, w.unspent.AddRaw(1).GTE(old.unspent), "%s: bid %s went from %s to %s", when, id, old.unspent, w.unspent)
		}
		now[id] = w
	}
	m.worth = now
}

// dMixed drives every module at once with the same few accounts.
type dMixed struct {
	worth map[string]dWorth
	*dWorld
	rng    *rand.Rand
	done   map[string]int
	names  []string
	bids   map[uint64]string
	orders []string
	supply map[string]string
}

var dMix = []string{"alice", "bob", "carol", "dave", "erin"}

func dOpenAll(t testing.TB, seed int64) *dMixed {
	m := &dMixed{dWorld: dNew(t), rng: rand.New(rand.NewSource(seed)), done: map[string]int{}, names: dMix, bids: map[uint64]string{}, supply: map[string]string{}}
	m.perp("acme/gold", dGold, 50_000_000, func(c *perps.Config) {
		c.FundingPeriodSeconds, c.FundingGraceSeconds, c.PremiumMaxAgeSeconds = 60, 20, 40
	})
	m.perp("acme/silver", dSilver, 50_000_000, func(c *perps.Config) {
		c.FundingPeriodSeconds, c.FundingGraceSeconds, c.PremiumMaxAgeSeconds = 70, 20, 40
	})
	m.lending("owner", "acme/loans", dGold, 100_000_000)
	m.lending("owner", "acme/loans2", dSilver, 100_000_000)
	m.pool("acme/fund", func(t *vaults.Terms) { t.RateBps, t.SubsidyBps = 10_000, 10_000 })
	m.pool("acme/quiet")
	m.invest("owner", "acme/quiet", 123_456_789)
	m.guarded("acme/cp", poolguard.Curve{Kind: poolguard.CurveKind_CURVE_KIND_CONSTANT_PRODUCT, FeeBps: 30, RetainedFeeBps: 2_000}, 1_000_000)
	m.guarded("acme/pcl", poolguard.Curve{Kind: poolguard.CurveKind_CURVE_KIND_PCL, FeeBps: 26, MaxFeeBps: 45, FeeGamma: 230_000_000_000_000, Amp: 4_000, Gamma: 145_000_000_000_000,
		HalfTimeSeconds: 600, MinStepBps: 10, MaxStepBps: 50, RetainedFeeBps: 5_000}, 1_000_000)
	m.do(&spot.MsgCreateMarket{Owner: m.who("owner"), Id: "acme/spot", BaseDenom: dGold, QuoteDenom: Denom, Lot: dn(10), Tick: dn(10), MinLots: 1, BatchBlocks: 1}, nil)
	for _, name := range m.names {
		m.trader(name)
		m.margin(name, "acme/gold", 20_000_000)
		m.margin(name, "acme/silver", 20_000_000)
		m.do(&vaults.MsgSetLine{Manager: m.who("owner"), Pool: "acme/fund", Borrower: m.who(name), Ceiling: dn(50_000_000), RepayByUnixTime: m.Unix() + 3_000}, nil)
	}
	m.margin("bidder", "acme/gold", 1_000_000_000)
	m.margin("bidder", "acme/silver", 1_000_000_000)
	m.do(&vaults.MsgFundReserve{Sponsor: m.who("owner"), OperationId: m.op(), Pool: "acme/fund", Amount: dn(1_000)}, nil)
	m.invest("dave", "acme/fund", 20_000_000)
	program := &incentives.MsgCreateProgram{Owner: m.who("owner"), Admin: m.who("owner"), Id: "acme/rewards", Denoms: []string{dGold, Denom}, StartHeight: m.Height() + 5, EpochBlocks: 7, Epochs: 1_000, NoticeBlocks: 2}
	m.do(program, nil)
	m.do(&incentives.MsgAddGauge{Owner: m.who("owner"), Program: "acme/rewards", LpDenom: dSilver, MinBps: 0, MaxBps: 10_000}, nil)
	huge := sdkmath.NewInt(1_000_000).Mul(sdkmath.NewInt(1_000_000_000_000_000_000))
	m.do(&incentives.MsgFund{Funder: m.who("owner"), OperationId: m.op(), Program: "acme/rewards", Amount: sdk.NewCoins(dusd(1_000_000), sdk.NewInt64Coin(dGold, 777))}, nil)
	m.do(&incentives.MsgSchedulePlan{Owner: m.who("owner"), Program: "acme/rewards", Plan: incentives.Plan{Emissions: sdk.NewCoins(dusd(10_007), sdk.NewInt64Coin(dGold, 13)),
		Weights: []incentives.Weight{{Gauge: 1, Bps: 9_000, Caps: []incentives.Cap{{Denom: dGold, Amount: huge}, {Denom: Denom, Amount: huge}}}}, IdleBps: 1_000}}, nil)
	for _, d := range []string{Denom, dGold, dSilver} {
		m.supply[d] = m.App.Keepers.BankKeeper.GetSupply(m.Ctx, d).Amount.String()
	}
	m.next(5)
	return m
}

func (m *dMixed) pick(list ...string) string { return list[m.rng.Intn(len(list))] }

func (m *dMixed) amount(most int64) int64 {
	switch m.rng.Intn(6) {
	case 0:
		return 1 + m.rng.Int63n(5)
	case 1:
		return most
	}
	return 1 + m.rng.Int63n(most)
}

// try counts what the modules accept. What they refuse must change nothing,
// which send makes sure of like a transaction does.
func (m *dMixed) try(what string, err error) bool {
	if err == nil {
		m.done[what]++
		return true
	}
	m.done[what+" refused"]++
	return false
}

func (m *dMixed) step() {
	who, other := m.pick(m.names...), m.pick(m.names...)
	perp, base := "acme/gold", dGold
	if m.rng.Intn(2) == 0 {
		perp, base = "acme/silver", dSilver
	}
	loans := map[string]string{dGold: "acme/loans", dSilver: "acme/loans2"}[base]
	index := uint64(m.price[base] / 10)
	pool := m.pick("acme/cp", "acme/pcl")
	active := m.perpMarket(perp).Lifecycle == perps.Lifecycle_LIFECYCLE_ACTIVE
	switch m.rng.Intn(34) {
	case 0, 1, 2, 32, 33:
		if who != other && active {
			price := index * uint64(9_800+m.rng.Intn(400)) / 10_000
			m.try("perp trade", m.trade(who, other, perp, uint64(m.amount(1_500)), price))
		}
	case 3:
		m.try("perp deposit", m.send(&perps.MsgDeposit{Payer: m.who(who), OperationId: m.op(), Market: perp, Trader: m.who(other), Amount: dn(m.amount(5_000_000))}, nil))
	case 4:
		m.try("perp withdraw", m.send(&perps.MsgWithdraw{Trader: m.who(who), OperationId: m.op(), Market: perp, Amount: dn(m.amount(20_000_000) - 1)}, nil))
	case 5, 6:
		for _, name := range m.names {
			if p := m.perpPosition(name, perp); p.Lots != 0 && name != other && active {
				mark, _ := m.perpMarket(perp).Mark(index)
				lots := p.AbsLots()
				if m.rng.Intn(2) == 0 {
					lots = (lots + 3) / 4
				}
				if _, err := m.closeOut(name, other, perp, lots, mark); m.try("perp liquidation", err) {
					break
				}
			}
		}
	case 7:
		m.try("perp loss", m.send(&perps.MsgSettleLoss{Signer: m.who(who), Market: perp, Trader: m.who(other)}, nil))
	case 8:
		m.try("collateral in", m.send(&lend.MsgDepositCollateral{Payer: m.who(who), OperationId: m.op(), Market: loans, Borrower: m.who(who), Amount: dn(m.amount(20_000))}, nil))
	case 9:
		m.try("collateral out", m.send(&lend.MsgWithdrawCollateral{Borrower: m.who(who), OperationId: m.op(), Market: loans, Amount: dn(m.amount(20_000))}, nil))
	case 10, 11:
		p := m.lendPosition(who, loans)
		if room := p.Collateral.Int64()*m.price[base]/1_000*6/10 - p.Debt.Int64(); room > 0 {
			if m.rng.Intn(3) == 0 {
				room = m.amount(room)
			}
			m.try("borrow", m.send(&lend.MsgBorrow{Borrower: m.who(who), OperationId: m.op(), Market: loans, Amount: dn(room)}, nil))
		}
	case 12:
		if p := m.lendPosition(who, loans); p.Debt.IsPositive() {
			m.try("repay", m.send(&lend.MsgRepay{Payer: m.who(other), OperationId: m.op(), Market: loans, Borrower: m.who(who), Amount: dn(m.amount(p.Debt.Int64()))}, nil))
		}
	case 13, 14, 30, 31:
		for _, name := range m.names {
			_ = m.send(&lend.MsgMarkPosition{Signer: m.who(who), Market: loans, Borrower: m.who(name)}, nil)
			_, err := m.seize(name, loans)
			m.try("loan liquidation", err)
			_ = m.send(&lend.MsgWithdrawCredit{Signer: m.who(who), Market: loans, Borrower: m.who(name)}, nil)
		}
	case 15, 16:
		id, err := m.bid(who, loans+"-queue", uint32(m.rng.Intn(3)), m.amount(3_000_000))
		if m.try("bid", err) {
			m.bids[id<<1|uint64(len(loans)&1)] = who
		}
	case 17:
		for id, name := range m.sorted() {
			m.try("retract", m.send(&queue.MsgRetractBid{Bidder: m.who(name.who), OperationId: m.op(), Queue: name.queue, Bid: name.bid, Amount: dn(m.amount(1_000_000) - 1)}, nil))
			m.try("claim", m.send(&queue.MsgClaimCollateral{Signer: m.who(who), Queue: name.queue, Bid: name.bid}, nil))
			if id > 3 {
				break
			}
		}
	case 18:
		m.try("vault deposit", m.send(&vaults.MsgDeposit{Owner: m.who(who), OperationId: m.op(), Pool: "acme/fund", Amount: dusd(m.amount(30_000_000)), MinShares: dn(0)}, nil))
	case 19:
		if s := m.shares(who, "acme/fund"); s.IsPositive() {
			part := s.MulRaw(1 + m.rng.Int63n(100)).QuoRaw(100)
			m.try("vault redeem", m.send(&vaults.MsgRedeem{Owner: m.who(who), OperationId: m.op(), Pool: "acme/fund", Shares: part, MinAmount: dn(0)}, nil))
		}
	case 20:
		if s := m.shares(who, "acme/fund"); s.IsPositive() {
			m.try("vault in kind", m.send(&vaults.MsgRedeemInKind{Owner: m.who(who), OperationId: m.op(), Pool: "acme/fund", Shares: s.QuoRaw(2)}, nil))
		}
	case 21:
		m.try("vault draw", m.send(&vaults.MsgDraw{Borrower: m.who(who), OperationId: m.op(), Pool: "acme/fund", Amount: dn(m.amount(10_000_000))}, nil))
	case 22:
		m.try("vault repay", m.send(&vaults.MsgRepay{Payer: m.who(other), OperationId: m.op(), Pool: "acme/fund", Borrower: m.who(who), Amount: dn(m.amount(5_000_000))}, nil))
	case 23:
		gold := m.amount(20_000)
		pay, receive := dusd(gold*m.price[dGold]/1_000), sdk.NewInt64Coin(dGold, gold)
		if m.rng.Intn(2) == 0 {
			pay, receive = receive, pay
		}
		m.try("vault trade", m.send(&vaults.MsgTrade{Manager: m.who("owner"), Counterparty: m.who(who), OperationId: m.op(), Pool: "acme/fund", Pay: pay, Receive: receive}, nil))
	case 24:
		coin := sdk.NewInt64Coin(dGold, m.amount(30_000))
		if m.rng.Intn(2) == 0 {
			coin = dusd(m.amount(3_000_000))
		}
		m.try("swap", m.send(&poolguard.MsgSwap{Trader: m.who(who), OperationId: m.op(), Pool: pool, GuardVersion: 1, Amount: coin, MinReceived: dn(0)}, nil))
	case 25:
		coin := sdk.NewInt64Coin(dGold, m.amount(20_000))
		if m.rng.Intn(2) == 0 {
			coin = dusd(m.amount(2_000_000))
		}
		m.try("one-sided add", m.send(&poolguard.MsgAddOneSided{Owner: m.who(who), OperationId: m.op(), Pool: pool, GuardVersion: 1, Amount: coin, MinShares: dn(0)}, nil))
		m.try("pool add", m.send(&poolguard.MsgAddLiquidity{Owner: m.who(who), OperationId: m.op(), Pool: pool, GuardVersion: 1, MaxAmounts: []sdkmath.Int{dn(m.amount(20_000)), dn(m.amount(2_000_000))}, MinShares: dn(0)}, nil))
	case 26:
		if s, err := m.App.Keepers.PoolGuardKeeper.Shares.Get(m.Ctx, collections.Join(pool, m.who(who))); err == nil && s.Shares.IsPositive() {
			part := dn(m.amount(s.Shares.Int64()))
			if m.rng.Intn(2) == 0 {
				m.try("pool exit", m.send(&poolguard.MsgExit{Owner: m.who(who), OperationId: m.op(), Pool: pool, Shares: part, MinAmounts: []sdkmath.Int{dn(0), dn(0)}}, nil))
			} else {
				m.try("one-sided exit", m.send(&poolguard.MsgExitOneSided{Owner: m.who(who), OperationId: m.op(), Pool: pool, GuardVersion: 1, Shares: part, Denom: m.pick(dGold, Denom), MinReceived: dn(0)}, nil))
			}
			m.try("pool fees", m.send(&poolguard.MsgClaimFees{Owner: m.who(who), OperationId: m.op(), Pool: pool}, nil))
		}
	case 27, 28:
		price := uint64(m.price[dGold]/1_000) * uint64(97+m.rng.Intn(7)) / 100
		side := []spot.Side{spot.Side_SIDE_BUY, spot.Side_SIDE_SELL}[m.rng.Intn(2)]
		id, err := m.spotOrder(who, "acme/spot", side, uint64(m.amount(50)), max(price, 1))
		if m.try("spot order", err) {
			m.orders = append(m.orders, who+" "+id)
		}
		_, err = m.settleSpot("acme/spot")
		m.try("spot batch", err)
	case 29:
		m.try("stake", m.send(&incentives.MsgStake{Owner: m.who(who), OperationId: m.op(), Program: "acme/rewards", Gauge: 1, Amount: dn(m.amount(1_000))}, nil))
		m.try("unstake", m.send(&incentives.MsgUnstake{Owner: m.who(other), OperationId: m.op(), Program: "acme/rewards", Gauge: 1, Amount: dn(m.amount(1_000))}, nil))
		m.try("reward", m.send(&incentives.MsgClaim{Owner: m.who(other), OperationId: m.op(), Program: "acme/rewards", Gauge: 1}, nil))
	}
}

// crash takes a fifth off both prices and sells whatever fails, in one block
// with an exit from the vault and a loan's repayment.
func (m *dMixed) crash() {
	for _, d := range []string{dGold, dSilver} {
		m.price[d] = max(20_000, m.price[d]*8/10)
	}
	m.next(1)
	m.done["crash"]++
	for _, ids := range [][2]string{{"acme/gold", "acme/loans"}, {"acme/silver", "acme/loans2"}} {
		base := m.perpMarket(ids[0]).Terms.IndexDenom
		mark, _ := m.perpMarket(ids[0]).Mark(uint64(m.price[base] / 10))
		for i, name := range m.names {
			for range 3 {
				_, err := m.seize(name, ids[1])
				m.try("loan liquidation", err)
			}
			if p := m.perpPosition(name, ids[0]); p.Lots != 0 && m.perpMarket(ids[0]).Lifecycle == perps.Lifecycle_LIFECYCLE_ACTIVE {
				lots := p.AbsLots()
				if _, err := m.closeOut(name, m.names[(i+1)%len(m.names)], ids[0], lots, mark); !m.try("perp liquidation", err) {
					_, err = m.closeOut(name, "bidder", ids[0], (lots+3)/4, mark)
					m.try("perp liquidation", err)
				}
			}
			if s := m.shares(name, "acme/fund"); s.IsPositive() {
				m.try("vault redeem", m.send(&vaults.MsgRedeem{Owner: m.who(name), OperationId: m.op(), Pool: "acme/fund", Shares: s.QuoRaw(3), MinAmount: dn(0)}, nil))
			}
		}
	}
	if m.rng.Intn(3) == 0 {
		m.reborn()
		m.done["restart"]++
	}
	m.conserved("after a crash")
}

type dBid struct {
	who, queue string
	bid        uint64
}

func (m *dMixed) sorted() (out []dBid) {
	var keys []uint64
	for k := range m.bids {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	if len(keys) > 1 {
		cut := m.rng.Intn(len(keys))
		keys = append(keys[cut:], keys[:cut]...)
	}
	for _, k := range keys {
		name := "acme/loans-queue"
		if k&1 == uint64(len("acme/loans2")&1) {
			name = "acme/loans2-queue"
		}
		out = append(out, dBid{m.bids[k], name, k >> 1})
	}
	return out
}

// custodies are all the addresses that may hold coins for others.
func (m *dMixed) custodies() map[string]string {
	k := m.App.Keepers
	out := map[string]string{m.Escrow().String(): "collateral", incentives.Address().String(): "incentives", authtypes.NewModuleAddress("distribution").String(): "distribution"}
	ps, err := market.Values(m.Ctx, k.PerpetualsKeeper.Markets)
	require.NoError(m.t, err)
	for _, x := range ps {
		out[x.Custody] = "perpetual " + x.Id
	}
	ls, err := market.Values(m.Ctx, k.MarketRiskKeeper.Markets)
	require.NoError(m.t, err)
	for _, x := range ls {
		out[x.Custody] = "loans " + x.Id
	}
	qs, err := market.Values(m.Ctx, k.LiquidationQueueKeeper.Queues)
	require.NoError(m.t, err)
	for _, x := range qs {
		out[x.Custody] = "queue " + x.Id
	}
	gs, err := market.Values(m.Ctx, k.PoolGuardKeeper.Pools)
	require.NoError(m.t, err)
	for _, x := range gs {
		out[x.Custody] = "pool " + x.Id
	}
	return out
}

// conserved checks the model: no coin is made or lost, and every coin is with
// an account or with a custody that is known.
func (m *dMixed) conserved(when string) {
	m.t.Helper()
	known := m.custodies()
	for name := range actors {
		known[newActor(name).String()] = name
	}
	for _, name := range append([]string{"owner", "lender", "bidder", "keeper", "eve"}, m.names...) {
		known[m.who(name)] = name
	}
	sums := map[string]sdkmath.Int{Denom: dn(0), dGold: dn(0), dSilver: dn(0)}
	m.App.Keepers.BankKeeper.IterateAllBalances(m.Ctx, func(a sdk.AccAddress, c sdk.Coin) bool {
		if sum, ok := sums[c.Denom]; ok {
			require.Contains(m.t, known, a.String(), "%s: %s is with a stranger", when, c)
			sums[c.Denom] = sum.Add(c.Amount)
		}
		return false
	})
	for d, want := range m.supply {
		require.Equal(m.t, want, sums[d].String(), "%s: %s", when, d)
		require.Equal(m.t, want, m.App.Keepers.BankKeeper.GetSupply(m.Ctx, d).Amount.String(), "%s: %s", when, d)
	}
	require.Zero(m.t, m.has(spot.ClearingAddress().String(), Denom)+m.has(spot.ClearingAddress().String(), dGold), when)
	require.EqualValues(m.t, 123_456_789, m.fundState("acme/quiet").Cash.Int64(), when)
	m.fair(when)
	m.sound()
}

// home closes everything. In the end no custody holds more than rounding left.
func (m *dMixed) home() {
	t := m.t
	for _, id := range []string{"acme/gold", "acme/silver"} {
		if m.perpMarket(id).Lifecycle == perps.Lifecycle_LIFECYCLE_ACTIVE {
			m.do(&perps.MsgEndMarket{Authority: m.who("settleauth"), Market: id}, nil)
		}
	}
	m.next(5)
	for _, id := range []string{"acme/gold", "acme/silver"} {
		require.Equal(t, perps.Lifecycle_LIFECYCLE_SETTLED, m.perpMarket(id).Lifecycle)
		for _, name := range append([]string{"bidder"}, m.names...) {
			_ = m.send(&perps.MsgWithdraw{Trader: m.who(name), OperationId: m.op(), Market: id, Amount: dn(0)}, nil)
		}
		_ = m.send(&perps.MsgWithdrawInsurance{Owner: m.who("owner"), OperationId: m.op(), Market: id}, nil)
	}
	for _, id := range []string{"acme/loans", "acme/loans2"} {
		var res lend.MsgProposeEventResponse
		m.do(&lend.MsgProposeEvent{Owner: m.who("owner"), Market: id, Kind: lend.EventKind_EVENT_KIND_DELIST, EffectiveUnixTime: m.Unix() + 60, Reference: "end"}, &res)
		m.do(&lend.MsgApproveEvent{SettlementAuthority: m.who("settleauth"), Market: id, Event: res.Event, Commitment: res.Commitment}, nil)
	}
	m.next(16)
	for _, id := range []string{"acme/loans", "acme/loans2"} {
		for i, name := range m.names {
			if p := m.lendPosition(name, id); i%2 == 0 && p.Debt.IsPositive() {
				m.do(&lend.MsgSettlePosition{Signer: m.who(name), Market: id, Borrower: m.who(name)}, nil)
			}
			if p := m.lendPosition(name, id); p.Debt.IsPositive() {
				m.do(&lend.MsgRepay{Payer: m.who("owner"), OperationId: m.op(), Market: id, Borrower: m.who(name), Amount: p.Debt}, nil)
			}
			if p := m.lendPosition(name, id); p.Collateral.IsPositive() {
				m.do(&lend.MsgWithdrawCollateral{Borrower: m.who(name), OperationId: m.op(), Market: id, Amount: p.Collateral}, nil)
			}
			_ = m.send(&lend.MsgWithdrawCredit{Signer: m.who("keeper"), Market: id, Borrower: m.who(name)}, nil)
		}
		x, err := m.App.Keepers.MarketRiskKeeper.Markets.Get(m.Ctx, id)
		require.NoError(t, err)
		if x.Reserve.IsPositive() {
			m.do(&lend.MsgWithdrawReserve{Owner: m.who("owner"), OperationId: m.op(), Market: id}, nil)
		}
		if x.Cash.IsPositive() || x.Inventory.IsPositive() {
			m.do(&lend.MsgRedeem{Lender: m.who("lender"), OperationId: m.op(), Market: id, Amount: x.Cash, Inventory: true}, nil)
		}
	}
	bids, err := market.Values(m.Ctx, m.App.Keepers.LiquidationQueueKeeper.Bids)
	require.NoError(t, err)
	for _, b := range bids {
		_ = m.send(&queue.MsgRetractBid{Bidder: b.Bidder, OperationId: m.op(), Queue: b.Queue, Bid: b.Id, Amount: dn(0)}, nil)
		_ = m.send(&queue.MsgClaimCollateral{Signer: m.who("keeper"), Queue: b.Queue, Bid: b.Id}, nil)
	}
	for _, name := range m.names {
		_ = m.send(&vaults.MsgRepay{Payer: m.who(name), OperationId: m.op(), Pool: "acme/fund", Borrower: m.who(name), Amount: dn(m.debt(name))}, nil)
	}
	require.True(t, m.fundState("acme/fund").Principal.IsZero(), "a loan is left")
	if h := m.fundState("acme/fund").Holdings; len(h) > 0 && h[0].Amount.IsPositive() {
		m.do(&vaults.MsgTrade{Manager: m.who("owner"), Counterparty: m.who("alice"), OperationId: m.op(), Pool: "acme/fund", Pay: sdk.Coin{Denom: dGold, Amount: h[0].Amount},
			Receive: dusd(h[0].Amount.Int64()*m.price[dGold]/1_000 + 1)}, nil)
	}
	m.next(5)
	for range 3 {
		for _, name := range m.names {
			if s, err := m.App.Keepers.VaultsKeeper.Shares.Get(m.Ctx, collections.Join("acme/fund", m.who(name))); err == nil && s.Amount.GT(s.Locked) {
				_ = m.send(&vaults.MsgRedeem{Owner: m.who(name), OperationId: m.op(), Pool: "acme/fund", Shares: s.Amount.Sub(s.Locked), MinAmount: dn(0)}, nil)
			}
		}
		m.next(5)
	}
	for _, id := range []string{"acme/cp", "acme/pcl"} {
		for _, name := range append([]string{"owner"}, m.names...) {
			if s, err := m.App.Keepers.PoolGuardKeeper.Shares.Get(m.Ctx, collections.Join(id, m.who(name))); err == nil {
				if s.Shares.IsPositive() {
					m.do(&poolguard.MsgExit{Owner: m.who(name), OperationId: m.op(), Pool: id, Shares: s.Shares, MinAmounts: []sdkmath.Int{dn(0), dn(0)}}, nil)
				}
				_ = m.send(&poolguard.MsgClaimFees{Owner: m.who(name), OperationId: m.op(), Pool: id}, nil)
			}
		}
	}
	m.conserved("at the end")
	for a, what := range m.custodies() {
		if what == "collateral" || what == "distribution" || what == "incentives" {
			continue
		}
		for _, d := range []string{Denom, dGold, dSilver} {
			// A round leaves less than a unit for each bidder in it.
			require.LessOrEqual(t, m.has(a, d), int64(len(bids)+10), "%s of %s is stuck", d, what)
		}
	}
	f := m.fundState("acme/fund")
	require.LessOrEqual(t, f.Cash.Int64()+f.PendingDeposits.Int64()+f.Payable.Int64(), int64(10), "%+v", f)
}

func (m *dMixed) debt(name string) int64 {
	l, err := m.App.Keepers.VaultsKeeper.Lines.Get(m.Ctx, collections.Join("acme/fund", m.who(name)))
	if err != nil {
		return 0
	}
	l.Accrue(m.accrued("acme/fund"))
	return l.Owed().Int64()
}

func (m *dMixed) accrued(id string) vaults.Pool {
	p := m.fundState(id)
	p.Accrue(m.Unix())
	return p
}

// All modules at once, with prices that jump, oracles that go silent and
// restarts at any moment.
func TestDMixedRuns(t *testing.T) {
	for i := range *dRuns {
		seed := *dSeed + int64(i)
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			m := dOpenAll(t, seed)
			for n := range *dSteps {
				m.step()
				if t.Failed() {
					t.Fatalf("seed %d step %d", seed, n)
				}
				if m.rng.Intn(3) == 0 {
					switch r := m.rng.Intn(100); {
					case r < 2:
						m.reborn()
						m.done["restart"]++
					case r < 6:
						m.SkipTime(time.Duration(m.rng.Intn(90)) * time.Second)
						m.NextBlock(1)
						m.done["silence"]++
					default:
						if m.rng.Intn(15) == 0 {
							m.crash()
							continue
						}
						for _, d := range []string{dGold, dSilver} {
							move := int64(m.rng.Intn(401) - 200)
							if m.rng.Intn(10) == 0 {
								move *= 8
							}
							m.price[d] = min(400_000, max(20_000, m.price[d]*(10_000+move)/10_000))
						}
						m.next(1)
					}
				}
				if n%10 == 0 {
					m.conserved(fmt.Sprintf("seed %d step %d", seed, n))
				}
			}
			m.next(1)
			m.home()
			var list []string
			for k, v := range m.done {
				list = append(list, fmt.Sprintf("%s %d", k, v))
			}
			sort.Strings(list)
			for len(list) > 0 {
				cut := min(12, len(list))
				t.Logf("%v", list[:cut])
				list = list[cut:]
			}
		})
	}
}
