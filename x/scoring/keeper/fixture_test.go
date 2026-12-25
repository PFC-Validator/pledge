package keeper_test

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"testing"
	"time"

	"cosmossdk.io/collections"
	sdkmath "cosmossdk.io/math"
	abci "github.com/cometbft/cometbft/abci/types"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	codectestutil "github.com/cosmos/cosmos-sdk/codec/testutil"
	"github.com/cosmos/cosmos-sdk/runtime"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdktestutil "github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
	govv1 "github.com/cosmos/cosmos-sdk/x/gov/types/v1"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/stretchr/testify/require"

	alliancetypes "github.com/terra-money/core/v2/x/alliance/types"
	"github.com/terra-money/core/v2/x/alliancelp/testutil"
	liquidity "github.com/terra-money/core/v2/x/liquidity/types"
	oracletypes "github.com/terra-money/core/v2/x/priceoracle/types"
	"github.com/terra-money/core/v2/x/scoring/keeper"
	"github.com/terra-money/core/v2/x/scoring/types"
)

var (
	gov      = testutil.Addr("gov")
	steward  = testutil.Addr("steward")
	stranger = testutil.Addr("stranger")
)

func dec(s string) sdkmath.LegacyDec { return sdkmath.LegacyMustNewDecFromStr(s) }

func ptr(s string) *sdkmath.LegacyDec {
	v := dec(s)
	return &v
}

// staking has validators whose consensus address is their operator address.
type staking struct {
	rates map[string]sdkmath.LegacyDec
	old   map[string]string
}

func (s *staking) GetValidator(_ context.Context, a sdk.ValAddress) (stakingtypes.Validator, error) {
	rate, ok := s.rates[a.String()]
	if !ok {
		return stakingtypes.Validator{}, stakingtypes.ErrNoValidatorFound
	}
	return stakingtypes.Validator{OperatorAddress: a.String(), Commission: stakingtypes.Commission{CommissionRates: stakingtypes.CommissionRates{Rate: rate}}}, nil
}

func (s *staking) GetValidatorByConsAddr(ctx context.Context, a sdk.ConsAddress) (stakingtypes.Validator, error) {
	return s.GetValidator(ctx, sdk.ValAddress(a))
}

func (s *staking) ValidatorByHistoricalConsAddr(ctx context.Context, a sdk.ConsAddress) (stakingtypes.Validator, error) {
	if now, ok := s.old[string(a)]; ok {
		return s.GetValidator(ctx, sdk.ValAddress(now))
	}
	return stakingtypes.Validator{}, stakingtypes.ErrNoValidatorFound
}

// prices has a value in units of 10^-6 for every feed.
type prices map[string]int64

func (p prices) Price(_ sdk.Context, feed string) (oracletypes.Price, oracletypes.PriceState, error) {
	v, ok := p[feed]
	if !ok {
		return oracletypes.Price{}, oracletypes.PriceState_PRICE_STATE_STALE, nil
	}
	return oracletypes.Price{Feed: feed, Value: sdkmath.NewInt(v), Decimals: 6, Base: feed, Quote: "USD"}, oracletypes.PriceState_PRICE_STATE_FRESH, nil
}

// pools has the readings that a test wrote. A missing one cannot be read, and
// one without shares makes the reader panic.
type pools map[string]keeper.Reading

func (p pools) ReadPool(ctx sdk.Context, pool types.Pool) (keeper.Reading, error) {
	r, ok := p[pool.Id]
	if !ok {
		return r, errors.New("no such pool")
	}
	if r.Shares.IsNil() {
		ctx.GasMeter().ConsumeGas(1<<40, "a pool that never ends")
	}
	return r, nil
}

func reading(a, b, shares, managed int64) keeper.Reading {
	return keeper.Reading{
		Reserves: [2]sdk.Coin{sdk.NewInt64Coin("uaa", a), sdk.NewInt64Coin("uusd", b)},
		Shares:   sdkmath.NewInt(shares), Managed: sdkmath.NewInt(managed),
	}
}

type alliances map[string]alliancetypes.AllianceAsset

func (a alliances) GetAssetByDenom(_ context.Context, denom string) (alliancetypes.AllianceAsset, bool) {
	v, ok := a[denom]
	return v, ok
}

func (a alliances) UpdateAllianceAsset(_ context.Context, asset alliancetypes.AllianceAsset) error {
	if asset.RewardWeight.LT(asset.RewardWeightRange.Min) || asset.RewardWeight.GT(asset.RewardWeightRange.Max) {
		return alliancetypes.ErrRewardWeightOutOfBound
	}
	a[asset.Denom] = asset
	return nil
}

func allied(denom, min, max, weight string) alliancetypes.AllianceAsset {
	return alliancetypes.AllianceAsset{
		Denom: denom, RewardWeight: dec(weight), RewardWeightRange: alliancetypes.RewardWeightRange{Min: dec(min), Max: dec(max)},
		RewardChangeRate: sdkmath.LegacyOneDec(), TotalTokens: sdkmath.ZeroInt(),
	}
}

type fixture struct {
	*testing.T
	ctx       sdk.Context
	keys      map[string]*storetypes.KVStoreKey
	k         *keeper.Keeper
	msg       types.MsgServer
	query     types.QueryServer
	staking   *staking
	prices    prices
	pools     pools
	alliances alliances
	proposals map[uint64]govv1.Proposal
	// set is who signs, and absent who does not though it should.
	set    []sdk.ValAddress
	absent map[int]bool
}

func val(i int) sdk.ValAddress { return binary.BigEndian.AppendUint32(make([]byte, 16), uint32(i)) }

func newFixture(t *testing.T, change ...func(*types.Params)) *fixture {
	t.Helper()
	keys := storetypes.NewKVStoreKeys(types.StoreKey)
	f := &fixture{
		T: t, keys: keys, staking: &staking{rates: map[string]sdkmath.LegacyDec{}, old: map[string]string{}},
		prices: prices{"aa": 2_000_000}, pools: pools{}, alliances: alliances{}, proposals: map[uint64]govv1.Proposal{}, absent: map[int]bool{},
	}
	f.ctx = sdktestutil.DefaultContextWithKeys(keys, nil, nil).WithBlockHeight(100).WithBlockTime(time.Unix(1_000, 0))
	f.k = keeper.NewKeeper(codectestutil.CodecOptions{}.NewCodec(), runtime.NewKVStoreService(keys[types.StoreKey]), f.staking, gov)
	f.k.SetSources(keeper.Sources{
		Prices: f.prices, Pools: f.pools, Alliance: f.alliances,
		Proposal: func(_ context.Context, id uint64) (govv1.Proposal, error) {
			p, ok := f.proposals[id]
			if !ok {
				return p, collections.ErrNotFound
			}
			return p, nil
		},
	})
	f.msg, f.query = keeper.NewMsgServerImpl(f.k), keeper.NewQueryServerImpl(f.k)
	g := types.DefaultGenesis()
	g.Params.PeriodBlocks, g.Params.SampleBlocks, g.Params.MaxLookbackPeriods, g.Params.KeepPeriods = 10, 2, 5, 6
	for _, do := range change {
		do(&g.Params)
	}
	require.NoError(t, f.k.InitGenesis(f.ctx, *g))
	return f
}

// join adds validators to the active set with a commission rate.
func (f *fixture) join(rate string, ids ...int) {
	for _, i := range ids {
		f.staking.rates[val(i).String()] = dec(rate)
		f.set = append(f.set, val(i))
	}
}

func (f *fixture) leave(i int) {
	for j, v := range f.set {
		if v.Equals(val(i)) {
			f.set = append(f.set[:j:j], f.set[j+1:]...)
			return
		}
	}
	f.Fatalf("%d is not in the set", i)
}

// blocks runs the module's begin block n times.
func (f *fixture) blocks(n int) {
	f.Helper()
	for range n {
		h := f.ctx.BlockHeight() + 1
		var votes []abci.VoteInfo
		for _, v := range f.set {
			flag := cmtproto.BlockIDFlagCommit
			if f.absent[int(binary.BigEndian.Uint32(v[16:]))] {
				flag = cmtproto.BlockIDFlagAbsent
			}
			votes = append(votes, abci.VoteInfo{Validator: abci.Validator{Address: v, Power: 1}, BlockIdFlag: flag})
		}
		header := f.ctx.BlockHeader()
		header.Height, header.Time, header.AppHash = h, time.Unix(1_000+6*h, 0), []byte(fmt.Sprint("state ", h))
		f.ctx = f.ctx.WithBlockHeader(header).WithVoteInfos(votes).WithEventManager(sdk.NewEventManager())
		f.k.BeginBlocker(f.ctx)
	}
}

// close runs the blocks to the end of the period.
func (f *fixture) close() {
	f.Helper()
	res, err := f.query.Status(f.ctx, nil)
	require.NoError(f, err)
	f.blocks(int(res.State.NextHeight - f.ctx.BlockHeight()))
}

func (f *fixture) closed() uint64 {
	f.Helper()
	res, err := f.query.Status(f.ctx, nil)
	require.NoError(f, err)
	return res.State.Period - 1
}

func (f *fixture) card(c types.Scorecard) {
	f.Helper()
	_, err := f.msg.SetScorecard(f.ctx, &types.MsgSetScorecard{Authority: gov, Scorecard: c})
	require.NoError(f, err)
}

// one is a card with a single metric that is marked from floor to target.
func one(kind types.Kind, m types.Metric, floor, target string) types.Scorecard {
	return types.Scorecard{
		Id: "card", Kind: kind, LookbackPeriods: 3, MinPeriods: 1, NeutralBps: 4_000,
		Criteria: []types.Criterion{{Metric: m, Floor: dec(floor), Target: dec(target), WeightBps: 10_000, MaxWeightBps: 10_000}},
	}
}

func (f *fixture) scores(card string) map[string]types.Score {
	f.Helper()
	res, err := f.query.Scores(f.ctx, &types.QueryScoresRequest{Scorecard: card})
	require.NoError(f, err)
	out := map[string]types.Score{}
	for _, s := range res.Scores {
		out[s.Subject] = s
	}
	return out
}

func (f *fixture) value(card, subject string) string {
	f.Helper()
	s, ok := f.scores(card)[subject]
	require.True(f, ok, "%s has no line", subject)
	if s.Marks[0].Value == nil {
		return ""
	}
	return s.Marks[0].Value.String()
}

// refused requires that do fails and leaves the store as it was.
func (f *fixture) refused(want error, do func() error) {
	f.Helper()
	before := testutil.Dump(f.T, f.ctx, f.keys)
	err := do()
	require.Error(f, err)
	if want != nil {
		require.ErrorIs(f, err, want)
	}
	require.Equal(f, before, testutil.Dump(f.T, f.ctx, f.keys))
}

// reimport writes the exported state into an empty store.
func (f *fixture) reimport() {
	f.Helper()
	before := testutil.Dump(f.T, f.ctx, f.keys)
	g, err := f.k.ExportGenesis(f.ctx)
	require.NoError(f, err)
	require.NoError(f, g.Validate())
	store := f.ctx.KVStore(f.keys[types.StoreKey])
	var stored [][]byte
	it := store.Iterator(nil, nil)
	for ; it.Valid(); it.Next() {
		stored = append(stored, it.Key())
	}
	require.NoError(f, it.Close())
	for _, key := range stored {
		store.Delete(key)
	}
	require.NoError(f, f.k.InitGenesis(f.ctx, *g))
	require.Equal(f, before, testutil.Dump(f.T, f.ctx, f.keys))
}

func watched(list ...types.Pool) types.PoolSet {
	return types.PoolSet{
		Unit: "USD", UnitExponent: 6, Pools: list,
		Assets: []liquidity.Asset{{Denom: "uaa", Base: "aa", Feed: "aa", Exponent: 6}, {Denom: "uusd", Base: "USD", Exponent: 6}},
	}
}

func (f *fixture) watch(list ...types.Pool) {
	f.Helper()
	_, err := f.msg.SetPools(f.ctx, &types.MsgSetPools{Authority: gov, Pools: watched(list...)})
	require.NoError(f, err)
}
