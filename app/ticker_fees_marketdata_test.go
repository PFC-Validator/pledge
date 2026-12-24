package app_test

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"testing"

	"cosmossdk.io/math"
	wasmkeeper "github.com/CosmWasm/wasmd/x/wasm/keeper"
	abci "github.com/cometbft/cometbft/abci/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"
	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/app/custom_queriers"
	fees "github.com/terra-money/core/v2/x/fees/types"
	liquidstaking "github.com/terra-money/core/v2/x/liquidstaking/types"
	marketdata "github.com/terra-money/core/v2/x/marketdata/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	"github.com/terra-money/core/v2/x/pledgeway/market"
	priceoracle "github.com/terra-money/core/v2/x/priceoracle/types"
	ticker "github.com/terra-money/core/v2/x/ticker/types"
	voteext "github.com/terra-money/core/v2/x/voteext/types"
)

// tickContracts are this module in WebAssembly text. Its sudo entry point
// stores the block that it was called in, and then does what END stands for:
// ok returns (i32.const 16), error returns (i32.const 32), trap is
// unreachable, and loop is (loop $l (br $l)) unreachable.
/*
(module
  (import "env" "db_write" (func $write (param i32 i32)))
  (memory (export "memory") 2)
  (global $next (mut i32) (i32.const 4096))
  (data (i32.const 16) "\00\01\00\00\3e\00\00\00\3e\00\00\00")
  (data (i32.const 32) "\80\01\00\00\0e\00\00\00\0e\00\00\00")
  (data (i32.const 48) "\00\02\00\00\01\00\00\00\01\00\00\00")
  (data (i32.const 256) "{\"ok\":{\"messages\":[],\"attributes\":[],\"events\":[],\"data\":null}}")
  (data (i32.const 384) "{\"error\":\"no\"}")
  (data (i32.const 512) "n")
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
  (func (export "sudo") (param $env i32) (param $msg i32) (result i32)
    (call $write (i32.const 48) (local.get $env))
    END))
*/
var tickContracts = map[string]string{
	"ok":    "AGFzbQEAAAABHwZgAn9/AGAAAGABfwF/YAF/AGADf39/AX9gAn9/AX8CEAEDZW52CGRiX3dyaXRlAAADBgUBAgMEBQUDAQACBgcBfwFBgCALB00GBm1lbW9yeQIAE2ludGVyZmFjZV92ZXJzaW9uXzgAAQhhbGxvY2F0ZQACCmRlYWxsb2NhdGUAAwtpbnN0YW50aWF0ZQAEBHN1ZG8ABQpHBQIACy8BAX8jACEBIAEgAUEMajYCACABIAA2AgQgAUEANgIIIAEgAGpBE2pBeHEkACABCwIACwQAQRALCgBBMCAAEABBEAsLkwEGAEEQCwwAAQAAPgAAAD4AAAAAQSALDIABAAAOAAAADgAAAABBMAsMAAIAAAEAAAABAAAAAEGAAgs+eyJvayI6eyJtZXNzYWdlcyI6W10sImF0dHJpYnV0ZXMiOltdLCJldmVudHMiOltdLCJkYXRhIjpudWxsfX0AQYADCw57ImVycm9yIjoibm8ifQBBgAQLAW4ANwRuYW1lAQgBAAV3cml0ZQIdAgICAARzaXplAQZyZWdpb24FAgADZW52AQNtc2cHBwEABG5leHQ=",
	"error": "AGFzbQEAAAABHwZgAn9/AGAAAGABfwF/YAF/AGADf39/AX9gAn9/AX8CEAEDZW52CGRiX3dyaXRlAAADBgUBAgMEBQUDAQACBgcBfwFBgCALB00GBm1lbW9yeQIAE2ludGVyZmFjZV92ZXJzaW9uXzgAAQhhbGxvY2F0ZQACCmRlYWxsb2NhdGUAAwtpbnN0YW50aWF0ZQAEBHN1ZG8ABQpHBQIACy8BAX8jACEBIAEgAUEMajYCACABIAA2AgQgAUEANgIIIAEgAGpBE2pBeHEkACABCwIACwQAQRALCgBBMCAAEABBIAsLkwEGAEEQCwwAAQAAPgAAAD4AAAAAQSALDIABAAAOAAAADgAAAABBMAsMAAIAAAEAAAABAAAAAEGAAgs+eyJvayI6eyJtZXNzYWdlcyI6W10sImF0dHJpYnV0ZXMiOltdLCJldmVudHMiOltdLCJkYXRhIjpudWxsfX0AQYADCw57ImVycm9yIjoibm8ifQBBgAQLAW4ANwRuYW1lAQgBAAV3cml0ZQIdAgICAARzaXplAQZyZWdpb24FAgADZW52AQNtc2cHBwEABG5leHQ=",
	"trap":  "AGFzbQEAAAABHwZgAn9/AGAAAGABfwF/YAF/AGADf39/AX9gAn9/AX8CEAEDZW52CGRiX3dyaXRlAAADBgUBAgMEBQUDAQACBgcBfwFBgCALB00GBm1lbW9yeQIAE2ludGVyZmFjZV92ZXJzaW9uXzgAAQhhbGxvY2F0ZQACCmRlYWxsb2NhdGUAAwtpbnN0YW50aWF0ZQAEBHN1ZG8ABQpGBQIACy8BAX8jACEBIAEgAUEMajYCACABIAA2AgQgAUEANgIIIAEgAGpBE2pBeHEkACABCwIACwQAQRALCQBBMCAAEAAACwuTAQYAQRALDAABAAA+AAAAPgAAAABBIAsMgAEAAA4AAAAOAAAAAEEwCwwAAgAAAQAAAAEAAAAAQYACCz57Im9rIjp7Im1lc3NhZ2VzIjpbXSwiYXR0cmlidXRlcyI6W10sImV2ZW50cyI6W10sImRhdGEiOm51bGx9fQBBgAMLDnsiZXJyb3IiOiJubyJ9AEGABAsBbgA3BG5hbWUBCAEABXdyaXRlAh0CAgIABHNpemUBBnJlZ2lvbgUCAANlbnYBA21zZwcHAQAEbmV4dA==",
	"loop":  "AGFzbQEAAAABHwZgAn9/AGAAAGABfwF/YAF/AGADf39/AX9gAn9/AX8CEAEDZW52CGRiX3dyaXRlAAADBgUBAgMEBQUDAQACBgcBfwFBgCALB00GBm1lbW9yeQIAE2ludGVyZmFjZV92ZXJzaW9uXzgAAQhhbGxvY2F0ZQACCmRlYWxsb2NhdGUAAwtpbnN0YW50aWF0ZQAEBHN1ZG8ABQpLBQIACy8BAX8jACEBIAEgAUEMajYCACABIAA2AgQgAUEANgIIIAEgAGpBE2pBeHEkACABCwIACwQAQRALDgBBMCAAEAADQAwACwALC5MBBgBBEAsMAAEAAD4AAAA+AAAAAEEgCwyAAQAADgAAAA4AAAAAQTALDAACAAABAAAAAQAAAABBgAILPnsib2siOnsibWVzc2FnZXMiOltdLCJhdHRyaWJ1dGVzIjpbXSwiZXZlbnRzIjpbXSwiZGF0YSI6bnVsbH19AEGAAwsOeyJlcnJvciI6Im5vIn0AQYAECwFuAD8EbmFtZQEIAQAFd3JpdGUCHQICAgAEc2l6ZQEGcmVnaW9uBQIAA2VudgEDbXNnAwYBBQEAAWwHBwEABG5leHQ=",
}

func (d *desk) gov() string { return authtypes.NewModuleAddress(govtypes.ModuleName).String() }

func (d *desk) contract(code []byte) sdk.AccAddress {
	d.t.Helper()
	k := wasmkeeper.NewGovPermissionKeeper(d.Keepers.WasmKeeper.Keeper)
	ctx := d.ctx()
	id, _, err := k.Create(ctx, d.addr("funder"), code, nil)
	require.NoError(d.t, err)
	contract, _, err := k.Instantiate(ctx, id, d.addr("funder"), nil, []byte("{}"), "test", nil)
	require.NoError(d.t, err)
	return contract
}

func (d *desk) tickContract(name string) sdk.AccAddress {
	code, err := base64.StdEncoding.DecodeString(tickContracts[name])
	require.NoError(d.t, err)
	return d.contract(code)
}

// lastTick is the height that a contract stored.
func (d *desk) lastTick(contract sdk.AccAddress) int64 {
	raw := d.Keepers.WasmKeeper.QueryRaw(d.ctx(), contract, []byte("n"))
	if raw == nil {
		return 0
	}
	var env struct{ Block struct{ Height int64 } }
	require.NoError(d.t, json.Unmarshal(raw, &env))
	return env.Block.Height
}

// Contracts that fail, trap or never return do not stop a block, and do not
// undo what the others did in it.
func TestTickerIsolatesRealContracts(t *testing.T) {
	d := newDesk(t, deskChain)
	names := []string{"ok", "error", "trap", "loop", "ok"}
	var contracts []sdk.AccAddress
	register := func(contract sdk.AccAddress) {
		d.do(&ticker.MsgRegisterTarget{Authority: d.gov(), Contract: contract.String(), IntervalBlocks: 1, GasLimit: 1_000_000, FailureThreshold: 3, Enabled: true}, nil)
	}
	for _, name := range names {
		contracts = append(contracts, d.tickContract(name))
		register(contracts[len(contracts)-1])
	}
	require.Error(t, d.try(&ticker.MsgRegisterTarget{Authority: d.address("funder"), Contract: contracts[0].String(), IntervalBlocks: 1, GasLimit: 1, FailureThreshold: 1}, nil))
	d.next()
	registered := d.LastBlockHeight()
	for range 3 {
		d.next()
		for i, name := range names {
			want := int64(0)
			if name == "ok" {
				want = d.LastBlockHeight()
			}
			require.Equal(t, want, d.lastTick(contracts[i]), "%s at %d", name, d.LastBlockHeight())
		}
	}
	d.next()
	state, err := d.Keepers.TickerKeeper.ExportGenesis(d.ctx())
	require.NoError(t, err)
	for i, want := range []ticker.Result{ticker.Result_RESULT_SUCCESS, ticker.Result_RESULT_ERROR, ticker.Result_RESULT_ERROR, ticker.Result_RESULT_OUT_OF_GAS, ticker.Result_RESULT_SUCCESS} {
		target := state.Targets[i]
		require.Equal(t, want, target.LastResult, "%s: %+v", names[i], target)
		require.Equal(t, names[i] != "ok", target.Suspended)
		require.LessOrEqual(t, target.LastGasUsed, uint64(1_100_000))
		if target.Suspended {
			require.EqualValues(t, 3, target.Failures)
			require.LessOrEqual(t, target.LastHeight, registered+3)
		}
	}
	// The same state with the same contracts starts another chain.
	exported, err := d.ExportAppStateAndValidators(false, nil, nil)
	require.NoError(t, err)
	again := openDeskApp(t, deskChain)
	_, err = again.InitChain(&abci.RequestInitChain{ChainId: deskChain, Time: d.now, InitialHeight: exported.Height, ConsensusParams: &exported.ConsensusParams, AppStateBytes: exported.AppState})
	require.NoError(t, err)
	next := &desk{TerraApp: again, t: t, chainID: deskChain, now: d.now, keys: d.keys}
	next.block(exported.Height)
	require.Equal(t, exported.Height, next.lastTick(contracts[0]))
}

// A fee reaches the community pool's own ledger, once, and is never taken
// from money that is spoken for.
func TestFeesReachTheCommunityPool(t *testing.T) {
	d := newDesk(t, deskChain)
	pool := func() int64 {
		p, err := d.Keepers.DistrKeeper.FeePool.Get(d.ctx())
		require.NoError(t, err)
		return p.CommunityPool.AmountOf(dollar).TruncateInt64()
	}
	balance := func(a sdk.AccAddress) int64 {
		return d.Keepers.BankKeeper.GetBalance(d.ctx(), a, dollar).Amount.Int64()
	}
	reserved := authtypes.NewModuleAddress(fees.ModuleName)
	require.True(t, d.Keepers.BankKeeper.BlockedAddr(reserved))
	require.NotNil(t, d.Keepers.AccountKeeper.GetModuleAccount(d.ctx(), fees.ModuleName))

	routes := d.Keepers.FeesKeeper.For("routes")
	charge := fees.Charge{Action: "completion", Operation: "r1", Fill: "1", Payer: d.address("funder"), Basis: sdk.NewInt64Coin(dollar, 500), Protected: math.NewInt(900)}
	_, _, err := routes.Collect(d.ctx(), charge)
	require.NoError(t, err)
	require.EqualValues(t, 1_000, balance(d.addr("funder")), "without a schedule everything is free")

	var params fees.QueryParamsResponse
	d.query("/pledge.fees.v1.Query/Params", &fees.QueryParamsRequest{}, &params)
	start := d.LastBlockHeight() + 2 + int64(params.Params.NoticeBlocks)
	schedule := fees.Schedule{EffectiveHeight: start, Reference: "proposal/1", Rules: []fees.Rule{{
		Module: "routes", Action: "completion", Formula: fees.Formula_FORMULA_FIXED, Fixed: sdk.NewCoins(sdk.NewInt64Coin(dollar, 30))}}}
	d.do(&fees.MsgSetSchedule{Authority: d.gov(), Schedule: schedule}, nil)
	d.next()
	ctx := d.ctx().WithBlockHeight(start)
	terms := &fees.Terms{Revision: 1, Action: "completion", MaxFee: sdk.NewInt64Coin(dollar, 30), MaxTotal: math.NewInt(530), Expires: pledgeway.Deadline{Height: start + 100}}
	charge.Terms = terms
	charge.Operation = "r2"
	for i := range 2 {
		receipt, replayed, err := routes.Collect(ctx, charge)
		require.NoError(t, err)
		require.Equal(t, i == 1, replayed)
		require.EqualValues(t, 30, receipt.Fee.Amount.Int64())
	}
	require.EqualValues(t, 970, balance(d.addr("funder")))
	require.EqualValues(t, 30, pool())

	charge.Operation, charge.Protected = "r3", math.NewInt(950)
	_, _, err = routes.Collect(ctx, charge)
	require.Error(t, err)
	require.EqualValues(t, 970, balance(d.addr("funder")))

	charge.Protected, charge.Fill = math.ZeroInt(), ""
	for _, operation := range []string{"r4", "r5"} {
		charge.Operation = operation
		_, _, err = routes.Reserve(ctx, charge)
		require.NoError(t, err)
	}
	require.EqualValues(t, 60, balance(reserved))
	_, _, err = routes.Settle(ctx, "r4", charge.Basis)
	require.NoError(t, err)
	_, _, err = routes.Release(ctx, "r5")
	require.NoError(t, err)
	require.Zero(t, balance(reserved))
	require.EqualValues(t, 940, balance(d.addr("funder")))
	require.EqualValues(t, 60, pool())
}

func (d *desk) query(path string, req, res proto.Message) {
	d.t.Helper()
	b, err := proto.Marshal(req)
	require.NoError(d.t, err)
	out, err := d.GRPCQueryRouter().Route(path)(d.ctx(), &abci.RequestQuery{Data: b, Path: path})
	require.NoError(d.t, err)
	require.NoError(d.t, proto.Unmarshal(out.Value, res))
}

// MD2: a contract reads what the native query says. The four votes go to the
// oracle's slot directly. How they get into a block is in the oracles' own
// application test.
func TestMD2ContractReadsTheNativeObservation(t *testing.T) {
	d := newDesk(t, deskChain)
	code, err := os.ReadFile("../.deps/wasmd/x/wasm/keeper/testdata/reflect_2_0.wasm")
	require.NoError(t, err)
	reader := d.contract(code)

	d.do(&priceoracle.MsgSetFeed{Authority: d.gov(), Feed: priceoracle.Feed{
		Id: "luna-usd", Version: 1, Base: "LUNA", Quote: "USD", Decimals: 6, MinValue: math.OneInt(), MaxValue: math.NewInt(10_000_000),
		MaxAgeSeconds: 3600, MaxAheadSeconds: 5, StaleAfterBlocks: 20, StaleAfterSeconds: 3600, ActivationHeight: d.LastBlockHeight() + 2, Source: "fixture"}}, nil)
	asset := func(a marketdata.Asset) marketdata.Ref {
		var res marketdata.MsgSetAssetResponse
		d.do(&marketdata.MsgSetAsset{Authority: d.gov(), Asset: a}, &res)
		return marketdata.Ref{Id: res.Binding.Id, Version: res.Binding.Version}
	}
	luna := asset(marketdata.Asset{ChainId: deskChain, Kind: marketdata.AssetKind_ASSET_KIND_BANK, Reference: "uluna", Symbol: "LUNA", Decimals: 6})
	usd := asset(marketdata.Asset{Kind: marketdata.AssetKind_ASSET_KIND_UNIT, Reference: "USD", Symbol: "USD", Decimals: 2})
	d.do(&marketdata.MsgSetSource{Authority: d.gov(), Source: marketdata.Source{
		Id: "luna-usd", Base: luna, Quote: usd, Decimals: 6, MaxAgeSeconds: 60, MinValue: math.ZeroInt(), MaxValue: math.ZeroInt(),
		Input: &marketdata.Source_Reference{Reference: &marketdata.Reference{Feed: "luna-usd", FeedVersion: 1, Base: "LUNA", Quote: "USD"}}}}, nil)
	d.next()
	d.next()

	vote := func(validators int, price int64) {
		slot := priceoracle.PriceSlot{Reports: []priceoracle.Report{{Feed: "luna-usd", Version: 1, Value: math.NewInt(price), ObservedAt: d.now.Unix()}}}
		b, err := slot.Marshal()
		require.NoError(t, err)
		votes := voteext.Votes{Height: d.LastBlockHeight(), TotalPower: 4}
		for i := range validators {
			votes.Votes = append(votes.Votes, voteext.Vote{Validator: []byte{byte(i)}, Power: 1, Data: b})
		}
		require.NoError(t, d.Keepers.PriceOracleKeeper.Slot().Apply(d.ctx(), votes))
	}
	path, request := "/pledge.marketdata.v1.Query/Observation", &marketdata.QueryObservationRequest{Id: "luna-usd", Version: 1}
	// read asks natively and through the contract, and compares the answers.
	read := func(d *desk) marketdata.Observation {
		var native marketdata.QueryObservationResponse
		d.query(path, request, &native)
		data, err := proto.Marshal(request)
		require.NoError(t, err)
		ask := func(kind string) []byte {
			q := fmt.Sprintf(`{"chain":{"request":{%q:{"path":%q,"data":%q}}}}`, kind, path, base64.StdEncoding.EncodeToString(data))
			res, err := d.Keepers.WasmKeeper.QuerySmart(d.ctx(), reader, []byte(q))
			require.NoError(t, err)
			var out struct{ Data []byte }
			require.NoError(t, json.Unmarshal(res, &out))
			return out.Data
		}
		want, err := d.GetAppCodec().MarshalJSON(&native)
		require.NoError(t, err)
		require.JSONEq(t, string(want), string(ask("stargate")))
		return native.Observation
	}
	missing := read(d)
	require.NotEqual(t, marketdata.Status_STATUS_VALID, missing.Status)

	vote(3, 500_000)
	d.next()
	good := read(d)
	require.Equal(t, marketdata.Status_STATUS_VALID, good.Status, "%+v", good)
	require.Equal(t, "500000", good.Value.String())
	vote(2, 900_000)
	d.next()
	same := read(d)
	require.Equal(t, good.Value.String(), same.Value.String())
	require.Equal(t, good.ObservedAt, same.ObservedAt, "two of four votes do not renew the price")

	var _ expected.MarketData = d.Keepers.MarketDataKeeper
	_, err = market.Price(d.ctx(), d.Keepers.MarketDataKeeper, "uluna", "USD", 60, 0)
	require.Error(t, err, "nothing is pinned for this pair")

	// Another node that starts from the state gives the same answer. No
	// application in this test has a price provider.
	exported, err := d.ExportAppStateAndValidators(false, nil, nil)
	require.NoError(t, err)
	again := openDeskApp(t, deskChain)
	_, err = again.InitChain(&abci.RequestInitChain{ChainId: deskChain, Time: d.now, InitialHeight: exported.Height, ConsensusParams: &exported.ConsensusParams, AppStateBytes: exported.AppState})
	require.NoError(t, err)
	next := &desk{TerraApp: again, t: t, chainID: deskChain, now: d.now, keys: d.keys}
	next.block(exported.Height)
	d.next()
	require.Equal(t, read(d), read(next))

	d.now = d.now.Add(61e9)
	d.next()
	require.Equal(t, marketdata.Status_STATUS_STALE, read(d).Status)
	_, err = d.Keepers.MarketDataKeeper.RequireValue(d.ctx(), marketdata.Ref{Id: "luna-usd", Version: 1}, 0)
	require.ErrorIs(t, err, pledgeway.ErrHeld)
}

// x/liquidstaking itself answers for its receipt. Before the first deposit it
// commits a rate of zero, which must not value anything.
func TestLiquidStakingRateInTheApplication(t *testing.T) {
	d := newDesk(t, deskChain)
	asset := func(a marketdata.Asset) marketdata.Ref {
		var res marketdata.MsgSetAssetResponse
		d.do(&marketdata.MsgSetAsset{Authority: d.gov(), Asset: a}, &res)
		return marketdata.Ref{Id: res.Binding.Id, Version: res.Binding.Version}
	}
	bank := func(denom string) marketdata.Ref {
		return asset(marketdata.Asset{ChainId: deskChain, Kind: marketdata.AssetKind_ASSET_KIND_BANK, Reference: denom, Symbol: denom, Decimals: 6})
	}
	usd := asset(marketdata.Asset{Kind: marketdata.AssetKind_ASSET_KIND_UNIT, Reference: "USD", Symbol: "USD", Decimals: 2})
	source := func(s marketdata.Source) marketdata.Ref {
		s.Quote, s.Decimals, s.MaxAgeSeconds, s.MinValue, s.MaxValue = usd, 6, 60, math.ZeroInt(), math.ZeroInt()
		d.do(&marketdata.MsgSetSource{Authority: d.gov(), Source: s}, nil)
		return marketdata.Ref{Id: s.Id, Version: 1}
	}
	luna := source(marketdata.Source{Id: "luna-usd", Base: bank("uluna"),
		Input: &marketdata.Source_Reference{Reference: &marketdata.Reference{Feed: "luna-usd", FeedVersion: 1, Base: "LUNA", Quote: "USD"}}})
	receipt := source(marketdata.Source{Id: "xluna-usd", Base: bank("xluna"),
		Input: &marketdata.Source_Redemption{Redemption: &marketdata.Redemption{Provider: "liquidstaking", MaxAgeBlocks: 5, Underlying: luna}}})
	d.next()
	var committed liquidstaking.QueryCommittedExchangeRateResponse
	d.query(custom_queriers.LiquidStakingCommittedRatePath, &liquidstaking.QueryCommittedExchangeRateRequest{}, &committed)
	require.True(t, math.LegacyMustNewDecFromStr(committed.Rate).IsZero())
	seen, err := d.Keepers.MarketDataKeeper.Observe(d.ctx(), receipt)
	require.NoError(t, err)
	require.NotEqual(t, marketdata.Status_STATUS_VALID, seen.Status)
	_, err = d.Keepers.MarketDataKeeper.RequireValue(d.ctx(), receipt, 0)
	require.ErrorIs(t, err, pledgeway.ErrHeld)
}
