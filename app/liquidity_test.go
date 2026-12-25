package app_test

import (
	"testing"

	"cosmossdk.io/collections"
	"cosmossdk.io/math"
	abci "github.com/cometbft/cometbft/abci/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"
	minttypes "github.com/cosmos/cosmos-sdk/x/mint/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/app/keepers"
	lp "github.com/terra-money/core/v2/x/alliancelp/types"
	incentives "github.com/terra-money/core/v2/x/incentives/types"
	jobs "github.com/terra-money/core/v2/x/jobs/types"
	liquidity "github.com/terra-money/core/v2/x/liquidity/types"
	riskkeeper "github.com/terra-money/core/v2/x/operationalrisk/keeper"
	risk "github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	"github.com/terra-money/core/v2/x/pledgeway/markettest"
	policy "github.com/terra-money/core/v2/x/policy/types"
	priceoracle "github.com/terra-money/core/v2/x/priceoracle/types"
)

const (
	pool  = "desk/ab"
	money = "desk/treasury"
)

// mark stores a price as if the validators had just accepted it.
func (d *desk) mark(base string) {
	d.t.Helper()
	feed := base + "-usd"
	require.NoError(d.t, d.Keepers.PriceOracleKeeper.Prices.Set(d.ctx(), collections.Join(feed, d.LastBlockHeight()), priceoracle.Price{
		Feed: feed, Version: 1, Value: math.NewInt(1_000_000), Decimals: 6, Base: base, Quote: "USD",
		SignedHeight: d.LastBlockHeight() - 1, AppliedHeight: d.LastBlockHeight(), ObservedAt: d.now.Unix(), Power: 3, TotalPower: 3, Simulated: true,
	}))
}

func rules(scope, admin, grantee, recovery string, actions []string, budgets map[string]int64) policy.Rules {
	r := policy.Rules{Scope: scope, Admin: admin, Recovery: []string{recovery}, RecoveryThreshold: 1, RelaxationDelayBlocks: 10,
		Grants: []policy.Grant{{Principal: grantee, Actions: actions, MaxAmount: math.ZeroInt()}}}
	for denom, capacity := range budgets {
		r.Budgets = append(r.Budgets, policy.Budget{Denom: denom, Capacity: math.NewInt(capacity), RefillPerBlock: math.ZeroInt()})
	}
	return r
}

func (d *desk) sound() {
	d.t.Helper()
	for _, check := range []func(sdk.Context) (string, bool){d.Keepers.AllianceLPKeeper.Invariant, d.Keepers.IncentivesKeeper.Invariant} {
		msg, broken := check(d.ctx())
		require.False(d.t, broken, msg)
	}
}

// Community pool funds are deployed by signed ticks, earn fees that go back to
// the pool and to the distributor, survive an export, and come home.
func TestTreasuryLiquidity(t *testing.T) {
	d := newDesk(t, deskChain)
	owner, strategist, trader := d.address("funder"), d.address("supplier"), d.address("buyer")
	gov := authtypes.NewModuleAddress(govtypes.ModuleName).String()
	all := sdk.NewCoins(sdk.NewInt64Coin("uaa", 100_000_000), sdk.NewInt64Coin("ubb", 100_000_000))
	for _, who := range []string{"funder", "buyer"} {
		require.NoError(t, d.Keepers.BankKeeper.MintCoins(d.ctx(), minttypes.ModuleName, all))
		require.NoError(t, d.Keepers.BankKeeper.SendCoinsFromModuleToAccount(d.ctx(), minttypes.ModuleName, d.addr(who), all))
	}
	grant := sdk.NewCoins(sdk.NewInt64Coin("uaa", 1_000_000))
	require.NoError(t, d.Keepers.DistrKeeper.FundCommunityPool(d.ctx(), grant, d.addr("funder")))
	config := liquidity.Config{
		Admin: d.address("servicer"), Strategist: strategist, Unit: "USD", Routes: []string{pool},
		Positions:   []liquidity.Band{{Venue: pool, MaxBps: 8_000}},
		EpochBlocks: 5, NoticeBlocks: 1, MaxPlanBlocks: 1_000, ToleranceBps: 100, MinTrade: math.NewInt(100),
		Terms: lp.Terms{TreasuryBps: 5_000, IncentiveBps: 5_000, IncentiveProgram: "desk/rewards"},
	}
	for _, denom := range []string{"uaa", "ubb"} {
		config.Assets = append(config.Assets, liquidity.Asset{Denom: denom, Base: denom[1:], Feed: denom[1:] + "-usd"})
		d.do(&priceoracle.MsgSetFeed{Authority: gov, Feed: priceoracle.Feed{
			Id: denom[1:] + "-usd", Version: 1, Base: denom[1:], Quote: "USD", Decimals: 6, MinValue: math.OneInt(), MaxValue: math.NewInt(10_000_000),
			MaxAgeSeconds: 3600, MaxAheadSeconds: 5, StaleAfterBlocks: 5, StaleAfterSeconds: 3600, ActivationHeight: 1, Source: "fixture", Simulated: true,
		}}, nil)
	}
	params := liquidity.DefaultParams()
	params.MinDelayBlocks = 10
	for _, msg := range []sdk.Msg{
		&policy.MsgCreateNamespace{Owner: owner, Name: "desk"},
		&lp.MsgCreateSimulatedPool{Authority: gov, Id: "ab", DenomA: "uaa", DenomB: "ubb", FeeBps: 30, FeeMode: lp.FeeMode_FEE_MODE_CLAIMABLE},
		&lp.MsgSimulatedProvide{Provider: owner, Pool: "ab", Max: sdk.NewCoins(sdk.NewInt64Coin("uaa", 50_000_000), sdk.NewInt64Coin("ubb", 50_000_000))},
		&lp.MsgRegisterVenue{Authority: gov, Id: pool, Kind: lp.SimulatedKind, Pool: "ab"},
		&liquidity.MsgUpdateParams{Authority: gov, Params: params},
		&incentives.MsgCreateProgram{Owner: owner, Admin: owner, Id: "desk/rewards", Denoms: []string{"uaa"}, StartHeight: d.LastBlockHeight() + 500, EpochBlocks: 10, Epochs: 2, NoticeBlocks: 1},
		&liquidity.MsgCreateMandate{Owner: owner, Id: money, DelayBlocks: 10, Config: config},
	} {
		d.do(msg, nil)
	}
	for _, r := range []policy.Rules{
		rules(money, owner, strategist, d.address("relay"), []string{expected.ActionRebalance, expected.ActionConvert}, map[string]int64{
			expected.LimitSlippage: 200, expected.LimitDivergence: 500, expected.LimitTurnover: 10_000, expected.LimitTrade: 1_000_000,
			expected.LimitCost: 100_000, "uaa": 10_000_000, "ubb": 10_000_000,
		}),
		rules(lp.PositionScope(money, pool), owner, strategist, d.address("relay"), []string{expected.ActionRebalance, expected.ActionProvide}, map[string]int64{
			expected.LimitWeight: 9_000, "uaa": 10_000_000, "ubb": 10_000_000,
		}),
	} {
		d.do(&policy.MsgSetRules{Signer: owner, Rules: r}, nil)
	}
	// The venue shares its scope type with the pools of x/poolguard. It has no
	// owner, so the owner of its namespace is the one who can restrict it.
	handler := riskkeeper.NativeHandler(lp.ModuleName, 1)
	restrict := &risk.MsgRegisterScope{Owner: d.address("servicer"), NamespaceOwner: owner, Appointment: risk.Appointment_APPOINTMENT_NAMESPACE, Version: risk.ScopeVersion{
		Scope: risk.ScopeID(risk.TypePool, pool), Handler: handler, EventVersion: risk.EventVersion,
		Actions: []risk.Action{markettest.Permit(expected.ActionProvide, risk.State_STATE_NORMAL), markettest.Permit(expected.ActionConvert, risk.State_STATE_NORMAL)},
		Recovery: risk.RecoveryRule{Guardian: d.address("relay"), Requester: owner, Reconciler: handler.Address, Authority: []string{d.address("buyer")},
			Threshold: 1, DelayBlocks: 2, ExpiryBlocks: 50},
	}}
	require.ErrorIs(t, d.try(restrict, nil), pledgeway.ErrUnauthorized)
	restrict.Owner = owner
	d.do(restrict, nil)
	unknown := *restrict
	unknown.Version.Scope = risk.ScopeID(risk.TypePool, "desk/nothing")
	require.ErrorIs(t, d.try(&unknown, nil), pledgeway.ErrNotFound)

	// Only governance spends from the community pool.
	fund := &lp.MsgFund{Funder: owner, OperationId: "prop-1", Account: money, Amount: grant, CommunityPool: true}
	require.ErrorIs(t, d.try(fund, nil), pledgeway.ErrUnauthorized)
	fund.Funder = gov
	d.do(fund, nil)
	d.next()
	res := d.send("supplier", &liquidity.MsgProposePlan{Strategist: strategist, Mandate: money, Targets: []liquidity.Target{{Venue: pool, Bps: 6_000}}, Blocks: 900})
	require.Zero(t, res.Code, res.Log)
	d.next()

	mandate := func() liquidity.Mandate {
		m, err := d.Keepers.LiquidityKeeper.GetMandate(d.ctx(), money)
		require.NoError(t, err)
		return m
	}
	run := func(epochs uint64) {
		t.Helper()
		for until := mandate().Epoch.Number + epochs; mandate().Epoch.Number < until || mandate().Epoch.Phase != liquidity.Phase_PHASE_CLOSED; {
			d.mark("aa")
			d.mark("bb")
			if m := mandate(); m.Epoch.Phase == liquidity.Phase_PHASE_CLOSED && d.LastBlockHeight()+1 < m.NextEpochHeight {
				d.next()
				continue
			}
			res := d.send("relay", &liquidity.MsgTick{Signer: d.address("relay"), Mandate: money})
			require.Zero(t, res.Code, res.Log)
			d.sound()
		}
	}
	run(4)
	position, err := d.Keepers.AllianceLPKeeper.GetPosition(d.ctx(), money, pool)
	require.NoError(t, err)
	require.InDelta(t, 300_000, position.Shares.Int64(), 5_000)

	// Fees reach the community pool and the distributor.
	community := func() math.LegacyDec {
		p, err := d.Keepers.DistrKeeper.FeePool.Get(d.ctx())
		require.NoError(t, err)
		return p.CommunityPool.AmountOf("uaa")
	}
	before := community()
	d.do(&lp.MsgSimulatedSwap{Trader: trader, Pool: "ab", Input: sdk.NewInt64Coin("uaa", 1_000_000), MinOutput: math.OneInt()}, nil)
	d.do(&lp.MsgSimulatedSwap{Trader: trader, Pool: "ab", Input: sdk.NewInt64Coin("ubb", 1_000_000), MinOutput: math.OneInt()}, nil)
	run(1)
	require.True(t, community().GT(before))
	require.True(t, d.Keepers.BankKeeper.GetBalance(d.ctx(), incentives.Address(), "uaa").IsPositive())
	// Nobody pays the reward account directly, and custody cannot be a wallet.
	require.True(t, d.Keepers.BankKeeper.BlockedAddr(incentives.Address()))

	// A job can have the ticks sent. One of its epochs is one of the mandate's.
	jobParams, err := d.Keepers.JobsKeeper.Params.Get(d.ctx())
	require.NoError(t, err)
	start := d.LastBlockHeight() + 2
	d.do(&jobs.MsgCreateClock{Owner: owner, Id: "desk/clock", Unit: jobs.Unit_UNIT_HEIGHT, Start: start, Length: 20}, nil)
	job := &jobs.MsgCreateJob{Owner: owner, Id: "desk/ticks", Terms: jobs.Terms{
		Clock: "desk/clock", Handler: keepers.HandlerLiquidityTick, Payload: []byte("desk/nothing"), CloseAfter: 20, MissedRule: jobs.MissedRule_MISSED_RULE_FALLBACK,
		MaxEpochs: 2, MaxWork: 5, MaxGas: jobParams.MaxGas, Reward: math.ZeroInt(),
	}}
	require.ErrorIs(t, d.try(job, nil), pledgeway.ErrNotFound)
	job.Terms.Payload = []byte(money)
	d.do(job, nil)
	d.next()
	epoch := mandate().Epoch.Number
	resolve := func(foreign bool) jobs.Execution {
		t.Helper()
		for {
			d.mark("aa")
			d.mark("bb")
			if m := mandate(); m.Epoch.Phase == liquidity.Phase_PHASE_CLOSED && d.LastBlockHeight()+1 < m.NextEpochHeight {
				d.next()
				continue
			}
			var res jobs.MsgRunJobResponse
			run := &jobs.MsgRunJob{Keeper: d.address("relay"), Job: "desk/ticks", Epoch: 1}
			if e, err := d.Keepers.JobsKeeper.GetJob(d.ctx(), "desk/ticks"); err == nil {
				run.Epoch = e.NextEpoch
			}
			d.do(run, &res)
			require.Len(t, res.Executions, 1)
			d.next()
			d.sound()
			if e := res.Executions[0]; e.State != jobs.ExecutionState_EXECUTION_STATE_RUNNING {
				return e
			}
			// The rest may come from somebody else.
			for foreign && mandate().Epoch.Phase != liquidity.Phase_PHASE_CLOSED {
				d.mark("aa")
				d.mark("bb")
				d.do(&liquidity.MsgTick{Signer: trader, Mandate: money}, nil)
				d.next()
			}
		}
	}
	first := resolve(false)
	require.Equal(t, jobs.ExecutionState_EXECUTION_STATE_SUCCEEDED, first.State)
	require.Greater(t, first.Work, uint64(3))
	require.Equal(t, epoch+1, mandate().Epoch.Number)
	for d.LastBlockHeight()+1 < start+20 {
		d.next()
	}
	second := resolve(true)
	require.Equal(t, jobs.ExecutionState_EXECUTION_STATE_SUCCEEDED, second.State)
	require.EqualValues(t, 2, second.Work)
	require.Equal(t, epoch+2, mandate().Epoch.Number)
	position, err = d.Keepers.AllianceLPKeeper.GetPosition(d.ctx(), money, pool)
	require.NoError(t, err)

	exported, err := d.ExportAppStateAndValidators(false, nil, nil)
	require.NoError(t, err)
	next := &desk{TerraApp: openDeskApp(t, deskChain), t: t, chainID: deskChain, now: d.now, keys: d.keys}
	_, err = next.InitChain(&abci.RequestInitChain{ChainId: deskChain, Time: d.now, InitialHeight: exported.Height,
		ConsensusParams: &exported.ConsensusParams, AppStateBytes: exported.AppState})
	require.NoError(t, err)
	next.block(exported.Height)
	d = next
	d.sound()
	again, err := d.Keepers.AllianceLPKeeper.GetPosition(d.ctx(), money, pool)
	require.NoError(t, err)
	require.Equal(t, position.Shares, again.Shares)

	// The way home needs no price, no plan and no strategist.
	d.next()
	before = community()
	res = d.send("servicer", &lp.MsgWindDown{Signer: d.address("servicer"), Account: money})
	require.Zero(t, res.Code, res.Log)
	res = d.send("relay", &lp.MsgUnwind{Signer: d.address("relay"), Account: money, Venue: pool, Shares: math.ZeroInt()})
	require.Zero(t, res.Code, res.Log)
	res = d.send("relay", &lp.MsgReturn{Signer: d.address("relay"), Account: money, Denom: "uaa"})
	require.Zero(t, res.Code, res.Log)
	d.sound()
	require.InDelta(t, 700_000, community().Sub(before).TruncateInt64(), 30_000)
	require.True(t, d.Keepers.BankKeeper.GetBalance(d.ctx(), lp.CustodyAddress(money), "uaa").IsZero())
}
