package app_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"testing"
	"time"

	"cosmossdk.io/collections"
	"cosmossdk.io/math"
	abci "github.com/cometbft/cometbft/abci/types"
	tmproto "github.com/cometbft/cometbft/proto/tendermint/types"
	tmtypes "github.com/cometbft/cometbft/types"
	cryptocodec "github.com/cosmos/cosmos-sdk/crypto/codec"
	"github.com/cosmos/cosmos-sdk/crypto/keys/ed25519"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	govv1 "github.com/cosmos/cosmos-sdk/x/gov/types/v1"
	slashingtypes "github.com/cosmos/cosmos-sdk/x/slashing/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/stretchr/testify/require"

	alliance "github.com/terra-money/core/v2/x/alliance/types"
	lp "github.com/terra-money/core/v2/x/alliancelp/types"
	incentives "github.com/terra-money/core/v2/x/incentives/types"
	liquidity "github.com/terra-money/core/v2/x/liquidity/types"
	liquidstaking "github.com/terra-money/core/v2/x/liquidstaking/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	policy "github.com/terra-money/core/v2/x/policy/types"
	priceoracle "github.com/terra-money/core/v2/x/priceoracle/types"
	scoring "github.com/terra-money/core/v2/x/scoring/types"
)

// pairContract is a pair of 100 LUNA and 300 dollars that answers the two
// queries of an Astroport or Terraswap pair, whatever its message. It is this
// text in WebAssembly, where ANSWER stands for the answers in base64:
/*
(module
  (memory (export "memory") 2)
  (global $next (mut i32) (i32.const 8192))
  (data (i32.const 16) "\00\01\00\00\3e\00\00\00\3e\00\00\00\00\02\00\00\e9\00\00\00\e9\00\00\00\00\08\00\00\e9\00\00\00\e9\00\00\00")
  (data (i32.const 256) "{\"ok\":{\"messages\":[],\"attributes\":[],\"events\":[],\"data\":null}}")
  (data (i32.const 512) "{\"ok\":\"eyJhc3NldF9pbmZvcyI6W3sibmF0aXZlX3Rva2VuIjp7ImRlbm9tIjoidWx1bmEifX0seyJuYXRpdmVfdG9rZW4iOnsiZGVub20iOiJ1dXNkeCJ9fV0sImNvbnRyYWN0X2FkZHIiOiJ4IiwibGlxdWlkaXR5X3Rva2VuIjoiZmFjdG9yeS9kZXNrL2xwIiwicGFpcl90eXBlIjp7Inh5ayI6e319fQ==\"}")
  (data (i32.const 2048) "{\"ok\":\"eyJhc3NldHMiOlt7ImluZm8iOnsibmF0aXZlX3Rva2VuIjp7ImRlbm9tIjoidXVzZHgifX0sImFtb3VudCI6IjMwMDAwMDAwMCJ9LHsiaW5mbyI6eyJuYXRpdmVfdG9rZW4iOnsiZGVub20iOiJ1bHVuYSJ9fSwiYW1vdW50IjoiMTAwMDAwMDAwIn1dLCJ0b3RhbF9zaGFyZSI6IjEwMDAwMDAifQ==\"}")
  (func (export "interface_version_8"))
  (func (export "allocate") (param $size i32) (result i32)
    (local $region i32)
    (local.set $region (global.get $next))
    (i32.store (local.get $region) (i32.add (local.get $region) (i32.const 12)))
    (i32.store offset=4 (local.get $region) (local.get $size))
    (i32.store offset=8 (local.get $region) (i32.const 0))
    (global.set $next (i32.and (i32.add (i32.add (local.get $region) (local.get $size)) (i32.const 19)) (i32.const -8)))
    (local.get $region))
  (func (export "deallocate") (param i32))
  (func (export "instantiate") (param i32 i32 i32) (result i32) (i32.const 16))
  (func (export "query") (param $env i32) (param $msg i32) (result i32)
    ;; {"pair":{}} has an a where {"pool":{}} has an o
    (if (result i32) (i32.eq (i32.load8_u offset=3 (i32.load (local.get $msg))) (i32.const 97))
      (then (i32.const 28)) (else (i32.const 40)))))
*/
const pairContract = "AGFzbQEAAAABGgVgAABgAX8Bf2ABfwBgA39/fwF/YAJ/fwF/AwYFAAECAwQFAwEAAgYIAX8BQYDAAAsHTgYGbWVtb3J5AgATaW50ZXJmYWNlX3ZlcnNpb25fOAAACGFsbG9jYXRlAAEKZGVhbGxvY2F0ZQACC2luc3RhbnRpYXRlAAMFcXVlcnkABApTBQIACy8BAX8jACEBIAEgAUEMajYCACABIAA2AgQgAUEANgIIIAEgAGpBE2pBeHEkACABCwIACwQAQRALFgAgASgCAC0AA0HhAEYEf0EcBUEoCwsLzgQEAEEQCyQAAQAAPgAAAD4AAAAAAgAA6QAAAOkAAAAACAAA6QAAAOkAAAAAQYACCz57Im9rIjp7Im1lc3NhZ2VzIjpbXSwiYXR0cmlidXRlcyI6W10sImV2ZW50cyI6W10sImRhdGEiOm51bGx9fQBBgAQL6QF7Im9rIjoiZXlKaGMzTmxkRjlwYm1admN5STZXM3NpYm1GMGFYWmxYM1J2YTJWdUlqcDdJbVJsYm05dElqb2lkV3gxYm1FaWZYMHNleUp1WVhScGRtVmZkRzlyWlc0aU9uc2laR1Z1YjIwaU9pSjFkWE5rZUNKOWZWMHNJbU52Ym5SeVlXTjBYMkZrWkhJaU9pSjRJaXdpYkdseGRXbGthWFI1WDNSdmEyVnVJam9pWm1GamRHOXllUzlrWlhOckwyeHdJaXdpY0dGcGNsOTBlWEJsSWpwN0luaDVheUk2ZTMxOWZRPT0ifQBBgBAL6QF7Im9rIjoiZXlKaGMzTmxkSE1pT2x0N0ltbHVabThpT25zaWJtRjBhWFpsWDNSdmEyVnVJanA3SW1SbGJtOXRJam9pZFhWelpIZ2lmWDBzSW1GdGIzVnVkQ0k2SWpNd01EQXdNREF3TUNKOUxIc2lhVzVtYnlJNmV5SnVZWFJwZG1WZmRHOXJaVzRpT25zaVpHVnViMjBpT2lKMWJIVnVZU0o5ZlN3aVlXMXZkVzUwSWpvaU1UQXdNREF3TURBd0luMWRMQ0owYjNSaGJGOXphR0Z5WlNJNklqRXdNREF3TURBaWZRPT0ifQ=="

const (
	pairPool  = "desk/pair"
	emptyPool = "desk/void"
	bookPool  = "desk/book"
	pairLP    = "factory/desk/lp"
	emptyLP   = "factory/desk/lq"
)

// emptyPair is pairContract with nothing in it and another LP token.
func emptyPair(code []byte) []byte {
	return regexp.MustCompile(`"ok":"[^"]+"`).ReplaceAllFunc(code, func(old []byte) []byte {
		answer, err := base64.StdEncoding.DecodeString(string(old[6 : len(old)-1]))
		if err != nil {
			panic(err)
		}
		answer = bytes.ReplaceAll(answer, []byte(pairLP), []byte(emptyLP))
		answer = regexp.MustCompile(`"amount":"\d+"`).ReplaceAllFunc(answer, func(b []byte) []byte {
			return append(append([]byte(`"amount":"`), bytes.Repeat([]byte("0"), len(b)-11)...), '"')
		})
		return fmt.Appendf(nil, `"ok":"%s"`, base64.StdEncoding.EncodeToString(answer))
	})
}

// scoreDesk is a chain with four validators whose signatures the test writes.
type scoreDesk struct {
	*desk
	validators []sdk.ValAddress
	consensus  []sdk.ConsAddress
	absent     map[int]bool
	// prices writes a price of LUNA in every block.
	prices, realPrices bool
}

func newScoreDesk(t *testing.T) *scoreDesk {
	d := &scoreDesk{desk: &desk{TerraApp: openDeskApp(t, deskChain), t: t, chainID: deskChain, now: deskStart, keys: deskKeys()}, absent: map[int]bool{}}
	d.votes = d.signatures
	set := &tmtypes.ValidatorSet{}
	for i := range 4 {
		key, err := cryptocodec.ToCmtPubKeyInterface(ed25519.GenPrivKeyFromSecret([]byte{byte(i)}).PubKey())
		require.NoError(t, err)
		set.Validators = append(set.Validators, tmtypes.NewValidator(key, 1))
		d.validators, d.consensus = append(d.validators, sdk.ValAddress(key.Address())), append(d.consensus, sdk.ConsAddress(key.Address()))
	}
	var accounts []authtypes.GenesisAccount
	var balances []banktypes.Balance
	for _, name := range []string{"funder", "supplier", "servicer", "buyer", "relay"} {
		accounts = append(accounts, authtypes.NewBaseAccount(d.addr(name), d.keys[name].PubKey(), 0, 0))
		balances = append(balances, banktypes.Balance{Address: d.address(name), Coins: sdk.NewCoins(
			sdk.NewInt64Coin("stake", 1_000_000_000), sdk.NewInt64Coin("uluna", 1_000_000_000), sdk.NewInt64Coin("uusdx", 1_000_000_000), sdk.NewInt64Coin(pairLP, 1_000_000), sdk.NewInt64Coin(emptyLP, 1_000_000)).Sort()})
	}
	// The funder has delegated to everybody.
	genesis, err := simtestutil.GenesisStateWithValSet(d.GetAppCodec(), d.DefaultGenesis(), set, accounts, balances...)
	require.NoError(t, err)
	// The helper bonds the stake of one validator only.
	var bank banktypes.GenesisState
	d.GetAppCodec().MustUnmarshalJSON(genesis[banktypes.ModuleName], &bank)
	for i, b := range bank.Balances {
		if b.Address == authtypes.NewModuleAddress(stakingtypes.BondedPoolName).String() {
			bank.Balances[i].Coins = b.Coins.MulInt(math.NewInt(int64(len(set.Validators))))
		}
	}
	genesis[banktypes.ModuleName] = d.GetAppCodec().MustMarshalJSON(&bank)
	var staked stakingtypes.GenesisState
	d.GetAppCodec().MustUnmarshalJSON(genesis[stakingtypes.ModuleName], &staked)
	for i := range staked.Validators {
		staked.Validators[i].Commission.MaxRate, staked.Validators[i].Commission.MaxChangeRate = math.LegacyOneDec(), math.LegacyOneDec()
	}
	genesis[stakingtypes.ModuleName] = d.GetAppCodec().MustMarshalJSON(&staked)
	watch := scoring.DefaultGenesis()
	watch.Params.PeriodBlocks, watch.Params.SampleBlocks = 30, 1
	genesis[scoring.ModuleName] = d.GetAppCodec().MustMarshalJSON(watch)
	state, err := json.Marshal(genesis)
	require.NoError(t, err)
	_, err = d.InitChain(&abci.RequestInitChain{ChainId: deskChain, Time: d.now, InitialHeight: 1,
		ConsensusParams: simtestutil.DefaultConsensusParams, AppStateBytes: state})
	require.NoError(t, err)
	d.next()
	for _, c := range d.consensus {
		require.NoError(t, d.Keepers.SlashingKeeper.SetValidatorSigningInfo(d.ctx(), c, slashingtypes.NewValidatorSigningInfo(c, 1, 0, time.Unix(0, 0), false, 0)))
	}
	return d
}

// signatures are in the commit of the last block.
func (d *scoreDesk) signatures() (votes []abci.VoteInfo) {
	if d.LastBlockHeight() == 0 {
		return nil
	}
	for i, c := range d.consensus {
		v, err := d.Keepers.StakingKeeper.GetValidatorByConsAddr(d.ctx(), c)
		require.NoError(d.t, err)
		flag := tmproto.BlockIDFlagCommit
		if d.absent[i] {
			flag = tmproto.BlockIDFlagAbsent
		}
		if v.IsBonded() {
			votes = append(votes, abci.VoteInfo{Validator: abci.Validator{Address: c, Power: 1}, BlockIdFlag: flag})
		}
	}
	return votes
}

// period runs to the next publication.
func (d *scoreDesk) period() {
	d.t.Helper()
	state, err := d.Keepers.ScoringKeeper.State.Get(d.ctx())
	require.NoError(d.t, err)
	for d.LastBlockHeight() < state.NextHeight {
		if d.prices {
			d.mark("luna")
		}
		if d.realPrices {
			key := collections.Join("luna-usd", d.LastBlockHeight())
			price, err := d.Keepers.PriceOracleKeeper.Prices.Get(d.ctx(), key)
			require.NoError(d.t, err)
			price.Simulated = false
			require.NoError(d.t, d.Keepers.PriceOracleKeeper.Prices.Set(d.ctx(), key, price))
		}
		d.next()
	}
}

func (d *scoreDesk) scores(card string) map[string]scoring.Score {
	d.t.Helper()
	_, list, err := d.Keepers.ScoringKeeper.ScoresAt(d.ctx(), card, d.LastBlockHeight())
	require.NoError(d.t, err)
	out := map[string]scoring.Score{}
	for _, s := range list {
		out[s.Subject] = s
	}
	return out
}

func criterion(m scoring.Metric, floor, target string, weight, least, most uint32) scoring.Criterion {
	return scoring.Criterion{Metric: m, Floor: math.LegacyMustNewDecFromStr(floor), Target: math.LegacyMustNewDecFromStr(target),
		WeightBps: weight, MinWeightBps: least, MaxWeightBps: most}
}

// Governance names the criteria and a steward. The chain watches validators
// and pools, the steward sets the weights with an ordinary transaction, and
// liquid staking, LP rewards and the Alliance follow the scores.
func TestAllocationByScore(t *testing.T) {
	d := newScoreDesk(t)
	gov, steward := d.gov(), d.address("servicer")
	// Enough that a slash leaves nobody without power.
	for _, v := range d.validators {
		d.do(stakingtypes.NewMsgDelegate(d.address("buyer"), v.String(), sdk.NewInt64Coin("uluna", 9_000_000)), nil)
	}
	d.period()

	five := math.LegacyNewDec(5)
	most := math.LegacyMustNewDecFromStr("0.5")
	commission := criterion(scoring.Metric_METRIC_COMMISSION, "0.2", "0", 1_000, 0, 5_000)
	commission.AtMost = &most
	card := scoring.Scorecard{
		Id: "validators", Kind: scoring.Kind_KIND_VALIDATORS, LookbackPeriods: 2, MinPeriods: 1, NeutralBps: 5_000,
		Steward: steward, StewardUntilHeight: 100_000, NoticeBlocks: 10,
		Criteria: []scoring.Criterion{
			criterion(scoring.Metric_METRIC_SIGNING, "0", "1", 5_000, 2_000, 8_000),
			criterion(scoring.Metric_METRIC_GOVERNANCE, "0", "1", 2_000, 0, 5_000),
			commission,
			criterion(scoring.Metric_METRIC_SLASHES, "2", "0", 1_000, 0, 5_000),
			{Metric: scoring.Metric_METRIC_RATING, Floor: math.LegacyZeroDec(), Target: five, WeightBps: 1_000, MaxWeightBps: 5_000},
		},
	}
	d.do(&scoring.MsgSetScorecard{Authority: gov, Scorecard: card}, nil)

	// The liquid staking pool follows the best three.
	epoch, err := d.Keepers.LiquidStakingKeeper.Epoch.Get(d.ctx())
	require.NoError(t, err)
	staking := liquidstaking.DefaultParams()
	staking.EntryMargin = 0
	d.do(&liquidstaking.MsgUpdateParams{Authority: gov, Params: staking}, nil)
	d.do(&liquidstaking.MsgSchedulePolicyRevision{Authority: gov, Revision: liquidstaking.PolicyRevision{
		Version: epoch.ActiveRevision + 1, FirstEpoch: epoch.Number + 1, Scorecard: "validators", MaxScoredValidators: 3, MinScoredValidators: 2,
	}}, nil)

	// What happens in this period: the first is absent for half of it, the
	// second changes its commission, the third gets slashed, and the first and
	// the second vote.
	voting := 5 * time.Second
	gp, err := d.Keepers.GovKeeper.Params.Get(d.ctx())
	require.NoError(t, err)
	gp.VotingPeriod, gp.MinDeposit = &voting, sdk.NewCoins(sdk.NewInt64Coin("stake", 1))
	require.NoError(t, d.Keepers.GovKeeper.Params.Set(d.ctx(), gp))
	proposal, err := govv1.NewMsgSubmitProposal(nil, sdk.NewCoins(sdk.NewInt64Coin("stake", 1)), d.address("funder"), "a question", "a question", "with an answer", false)
	require.NoError(t, err)
	d.do(proposal, nil)
	d.next()
	for _, i := range []int{0, 1} {
		d.do(govv1.NewMsgVote(sdk.AccAddress(d.validators[i]), 1, govv1.OptionYes, ""), nil)
	}
	rate := math.LegacyMustNewDecFromStr("0.01")
	d.do(stakingtypes.NewMsgEditValidator(d.validators[1].String(), stakingtypes.NewDescription("second", "", "", "", ""), &rate, nil), nil)
	_, err = d.Keepers.StakingKeeper.Slash(d.ctx(), d.consensus[2], d.LastBlockHeight(), 1, math.LegacyMustNewDecFromStr("0.01"))
	require.NoError(t, err)
	d.absent[0] = true
	d.period()
	d.absent[0] = false
	res := d.send("servicer", &scoring.MsgRate{Signer: steward, Scorecard: "validators", Subject: d.validators[3].String(), Rating: 5, Evidence: "https://example.com/1", Blocks: 1_000})
	require.Zero(t, res.Code, res.Log)
	d.period()
	for i, want := range [][]string{{"0.516", "1.000", "0.000", "0.000", "0.000"}, {"1.000", "1.000", "0.009", "0.000", "0.000"}, {"1.000", "0.000", "0.000", "1.000", "0.000"}, {"1.000", "0.000", "0.000", "0.000", "5.000"}} {
		var got []string
		for _, m := range d.scores("validators")[d.validators[i].String()].Marks {
			if m.Value == nil {
				got = append(got, "")
			} else {
				got = append(got, m.Value.String()[:5])
			}
		}
		require.Equal(t, want, got, "validator %d", i)
	}
	scores := d.scores("validators")
	before := scores[d.validators[3].String()].Score
	require.InDelta(t, 8_000, before, 60)

	// The steward gives the ratings more weight. It cannot leave the ranges.
	weights := []scoring.MetricWeight{{Metric: scoring.Metric_METRIC_SIGNING, Bps: 3_000}, {Metric: scoring.Metric_METRIC_GOVERNANCE, Bps: 0},
		{Metric: scoring.Metric_METRIC_COMMISSION, Bps: 1_000}, {Metric: scoring.Metric_METRIC_SLASHES, Bps: 1_000}, {Metric: scoring.Metric_METRIC_RATING, Bps: 5_000}}
	res = d.send("servicer", &scoring.MsgSetWeights{Signer: steward, Scorecard: "validators", Weights: weights})
	require.Zero(t, res.Code, res.Log)
	res = d.send("buyer", &scoring.MsgSetWeights{Signer: d.address("buyer"), Scorecard: "validators", Weights: weights})
	require.NotZero(t, res.Code)
	d.period()
	scores = d.scores("validators")
	require.InDelta(t, 10_000, scores[d.validators[3].String()].Score, 60)

	// The epoch of the pool takes the best three, and a deposit goes there.
	epoch, err = d.Keepers.LiquidStakingKeeper.Epoch.Get(d.ctx())
	require.NoError(t, err)
	d.now = epoch.NextBoundary
	d.next()
	epoch, err = d.Keepers.LiquidStakingKeeper.Epoch.Get(d.ctx())
	require.NoError(t, err)
	require.Len(t, epoch.Eligible, 3)
	require.NotZero(t, epoch.ScorePeriod)
	for _, w := range epoch.Eligible {
		require.EqualValues(t, scores[w.Validator].Score, w.Weight)
	}

	d.scoredPools(gov)
	// The first block after the restart is to change nothing by itself.
	params := scoring.DefaultParams()
	params.PeriodBlocks, params.SampleBlocks = 10_000, 10_000
	d.do(&scoring.MsgUpdateParams{Authority: gov, Params: params}, nil)
	d.desk.restarted()
}

// scoredPools watches a pair contract and a venue of the LP book, and lets
// rewards for LPs, the treasury's liquidity and Alliance weights follow.
func (d *scoreDesk) scoredPools(gov string) {
	d.t.Helper()
	t := d.t
	code, err := base64.StdEncoding.DecodeString(pairContract)
	require.NoError(t, err)
	pair, empty := d.contract(code), d.contract(emptyPair(code))
	// The book's pool has a third of the pair's liquidity.
	side := func(luna, dollars int64) sdk.Coins {
		return sdk.NewCoins(sdk.NewInt64Coin("uluna", luna), sdk.NewInt64Coin("uusdx", dollars))
	}
	owner := d.address("funder")
	d.do(&priceoracle.MsgSetFeed{Authority: gov, Feed: priceoracle.Feed{
		Id: "luna-usd", Version: 1, Base: "luna", Quote: "USD", Decimals: 6, MinValue: math.OneInt(), MaxValue: math.NewInt(10_000_000),
		MaxAgeSeconds: 3600, MaxAheadSeconds: 5, StaleAfterBlocks: 5, StaleAfterSeconds: 3600, ActivationHeight: 1, Source: "fixture", Simulated: true,
	}}, nil)
	d.do(&lp.MsgCreateSimulatedPool{Authority: gov, Id: "book", DenomA: "uluna", DenomB: "uusdx", FeeBps: 30, FeeMode: lp.FeeMode_FEE_MODE_CLAIMABLE}, nil)
	d.do(&lp.MsgSimulatedProvide{Provider: owner, Pool: "book", Max: side(50_000_000, 50_000_000)}, nil)
	d.do(&lp.MsgRegisterVenue{Authority: gov, Id: bookPool, Kind: lp.SimulatedKind, Pool: "book"}, nil)

	d.prices = true
	d.mark("luna")
	watched := &scoring.MsgSetPools{Authority: gov, Pools: scoring.PoolSet{
		Unit: "USD", UnitExponent: 6,
		Assets: []liquidity.Asset{{Denom: "uluna", Base: "luna", Feed: "luna-usd", Exponent: 6}, {Denom: "uusdx", Base: "USD", Exponent: 6}},
		Pools:  []scoring.Pool{{Id: bookPool}, {Id: pairPool, Contract: pair.String(), LpDenom: pairLP}, {Id: emptyPool, Contract: empty.String(), LpDenom: emptyLP}},
	}}
	unknown := *watched
	unknown.Pools.Pools = []scoring.Pool{{Id: pairPool, Contract: d.address("buyer")}}
	require.Error(t, d.try(&unknown, nil))
	d.do(watched, nil)
	d.do(&scoring.MsgSetScorecard{Authority: gov, Scorecard: scoring.Scorecard{
		Id: "pools", Kind: scoring.Kind_KIND_POOLS, LookbackPeriods: 1, MinPeriods: 1, NeutralBps: 0,
		Criteria: []scoring.Criterion{criterion(scoring.Metric_METRIC_DEPTH, "0", "1000", 9_000, 0, 10_000), criterion(scoring.Metric_METRIC_PRICE_GAP, "1", "0", 1_000, 0, 10_000)},
	}}, nil)

	d.do(&policy.MsgCreateNamespace{Owner: owner, Name: "desk"}, nil)
	// Rewards for LPs of the pair and of the one that is empty.
	d.do(&incentives.MsgCreateProgram{Owner: owner, Admin: owner, Id: "desk/rewards", Denoms: []string{"uluna"}, StartHeight: d.LastBlockHeight() + 200, EpochBlocks: 10, Epochs: 2, NoticeBlocks: 1}, nil)
	var scored, other incentives.MsgAddGaugeResponse
	d.do(&incentives.MsgAddGauge{Owner: owner, Program: "desk/rewards", LpDenom: pairLP, MaxBps: 10_000}, &scored)
	d.do(&incentives.MsgAddGauge{Owner: owner, Program: "desk/rewards", LpDenom: emptyLP, MaxBps: 10_000}, &other)
	limit := []incentives.Cap{{Denom: "uluna", Amount: incentives.Scale.MulRaw(1_000_000)}}
	plan := &incentives.MsgSchedulePlan{Owner: owner, Program: "desk/rewards", Plan: incentives.Plan{Emissions: sdk.NewCoins(sdk.NewInt64Coin("uluna", 1_000_000)), Scorecard: "pools",
		Weights: []incentives.Weight{{Gauge: scored.Gauge, Bps: 5_000, Caps: limit}, {Gauge: other.Gauge, Bps: 5_000, Caps: limit}}}}
	wrong := *plan
	wrong.Plan.Scorecard = "validators"
	require.ErrorIs(t, d.try(&wrong, nil), pledgeway.ErrState)
	d.do(plan, nil)

	// Alliance weights for the LP token of the pair, and of the one that is empty.
	for _, denom := range []string{pairLP, emptyLP} {
		d.do(&alliance.MsgCreateAlliance{Authority: gov, Denom: denom, RewardWeight: math.LegacyMustNewDecFromStr("0.1"), TakeRate: math.LegacyZeroDec(),
			RewardChangeRate: math.LegacyOneDec(), RewardWeightRange: alliance.RewardWeightRange{Min: math.LegacyMustNewDecFromStr("0.01"), Max: math.LegacyOneDec()}}, nil)
	}
	d.do(&scoring.MsgSetAllianceGauge{Authority: gov, Gauge: scoring.AllianceGauge{Scorecard: "pools", Denoms: []string{pairLP, emptyLP}, TotalWeight: math.LegacyMustNewDecFromStr("0.31"), EveryPeriods: 1}}, nil)

	// A made-up price is good enough for a simulated pool and not for a real one.
	d.period()
	d.period()
	require.Nil(t, d.scores("pools")[pairPool].Marks[0].Value)
	require.NotNil(t, d.scores("pools")[bookPool].Marks[0].Value)
	d.realPrices = true
	d.period()
	d.period()
	// Each of 100 LUNA and 300 dollars at a dollar is 346 of fair value.
	scores := d.scores("pools")
	require.Equal(t, "346.410161", scores[pairPool].Marks[0].Value.String()[:10])
	require.Equal(t, pairLP, scores[pairPool].LpDenom)
	require.Zero(t, scores[emptyPool].Score)
	require.Empty(t, scores[emptyPool].Refused)
	require.Equal(t, "100.000000", scores[bookPool].Marks[0].Value.String()[:10])
	require.Equal(t, "0.000000", scores[bookPool].Marks[1].Value.String()[:8])
	require.Equal(t, "1.000000", scores[pairPool].Marks[1].Value.String()[:8])
	for denom, want := range map[string]string{pairLP: "0.300000000000000000", emptyLP: "0.010000000000000000"} {
		asset, ok := d.Keepers.AllianceKeeper.GetAssetByDenom(d.ctx(), denom)
		require.True(t, ok)
		require.Equal(t, want, asset.RewardWeight.String(), denom)
	}

	d.do(&incentives.MsgFund{Funder: owner, OperationId: "fund", Program: "desk/rewards", Amount: sdk.NewCoins(sdk.NewInt64Coin("uluna", 2_000_000))}, nil)
	d.do(&incentives.MsgStake{Owner: owner, OperationId: "one", Program: "desk/rewards", Gauge: scored.Gauge, Amount: math.NewInt(1_000)}, nil)
	d.do(&incentives.MsgStake{Owner: owner, OperationId: "two", Program: "desk/rewards", Gauge: other.Gauge, Amount: math.NewInt(1_000)}, nil)
	for range 5 {
		d.period()
	}
	d.do(&incentives.MsgAdvance{Signer: owner, Program: "desk/rewards"}, nil)
	claim := func(gauge uint64) error {
		return d.try(&incentives.MsgClaim{Owner: owner, OperationId: fmt.Sprint("claim-", gauge), Program: "desk/rewards", Gauge: gauge, Denom: "uluna"}, nil)
	}
	held := d.holds(d.addr("funder"), "uluna")
	require.NoError(t, claim(scored.Gauge))
	require.InDelta(t, 2_000_000, d.holds(d.addr("funder"), "uluna")-held, 2)
	require.ErrorIs(t, claim(other.Gauge), pledgeway.ErrInsufficient)
}

// hugeAnswer is a contract that answers {"pair":{}} as a pair does and
// {"pool":{}} with an amount of two million digits.
const hugeAnswer = "AGFzbQEAAAABGgVgAABgAX8Bf2ABfwBgA39/fwF/YAJ/fwF/AwYFAAECAwQFAwEAMAYIAX8BQYDAAAsHTgYGbWVtb3J5AgATaW50ZXJmYWNlX3ZlcnNpb25fOAAACGFsbG9jYXRlAAEKZGVhbGxvY2F0ZQACC2luc3RhbnRpYXRlAAMFcXVlcnkABAp8BQIACy8BAX8jACEBIAEgAUEMajYCACABIAA2AgQgAUEANgIIIAEgAGpBE2pBeHEkACABCwIACwQAQRALPwEBfyABKAIALQADQeEARgR/QRwFQd+ABCECA0AgAkLO9I2b48nesTM3AAAgAkEIaiICQd+RpQFJDQALQSgLCwuNAwUAQRALJAABAAA+AAAAPgAAAAACAAA9AAAAPQAAAAAAAQBNSSgATUkoAABBgAILPnsib2siOnsibWVzc2FnZXMiOltdLCJhdHRyaWJ1dGVzIjpbXSwiZXZlbnRzIjpbXSwiZGF0YSI6bnVsbH19AEGABAs9eyJvayI6ImV5SnNhWEYxYVdScGRIbGZkRzlyWlc0aU9pSm1ZV04wYjNKNUwyUmxjMnN2YkhBaWZRPT0ifQBBgIAEC197Im9rIjoiSUNCN0ltRnpjMlYwY3lJNlczc2lhVzVtYnlJNmV5SnVZWFJwZG1WZmRHOXJaVzRpT25zaVpHVnViMjBpT2lKMWJIVnVZU0o5ZlN3aVlXMXZkVzUwSWpvaQBB35GlAQtuSW4wc2V5SnBibVp2SWpwN0ltNWhkR2wyWlY5MGIydGxiaUk2ZXlKa1pXNXZiU0k2SW5WMWMyUjRJbjE5TENKaGJXOTFiblFpT2lJMUluMWRMQ0owYjNSaGJGOXphR0Z5WlNJNklqWWlmUT09In0="

// The gas of a reading pays for what the contract writes and not for parsing
// it, so an answer that is too long is not parsed.
func TestAHugeAnswerDoesNotStallTheChain(t *testing.T) {
	d := newScoreDesk(t)
	code, err := base64.StdEncoding.DecodeString(hugeAnswer)
	require.NoError(t, err)
	pair := d.contract(code)
	d.next()
	k := d.Keepers.ScoringKeeper
	p := scoring.DefaultParams()
	p.SampleBlocks = 1
	require.NoError(t, k.Params.Set(d.ctx(), p))
	pool := scoring.Pool{Id: pairPool, Contract: pair.String(), LpDenom: pairLP}
	require.NoError(t, k.PoolSet.Set(d.ctx(), scoring.PoolSet{Unit: "USD", UnitExponent: 6, Pools: []scoring.Pool{pool}, Assets: []liquidity.Asset{
		{Denom: "uluna", Base: "luna", Feed: "luna-usd", Exponent: 6}, {Denom: "uusdx", Base: "USD", Exponent: 6},
	}}))
	require.NoError(t, k.PoolRecords.Set(d.ctx(), pairPool, scoring.NewPoolRecord(pairPool, 1)))
	start := time.Now()
	d.next()
	require.Less(t, time.Since(start), 2*time.Second)
	r, err := k.PoolRecords.Get(d.ctx(), pairPool)
	require.NoError(t, err)
	require.True(t, r.OpenHeight > 0 && r.OpenFailed)
}
