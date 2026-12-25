package keeper_test

import (
	"context"
	"errors"
	"testing"
	"time"

	corestore "cosmossdk.io/core/store"
	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/runtime"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/fees/keeper"
	"github.com/terra-money/core/v2/x/fees/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

const (
	luna = "uluna"
	usd  = "uusd"
)

func acc(name string) sdk.AccAddress {
	b := make([]byte, 20)
	copy(b, name)
	return b
}

func addr(name string) string { return acc(name).String() }

var (
	gov      = addr("gov")
	trader   = addr("trader")
	venue    = addr("venue")
	guardian = addr("guardian")
	pool     = authtypes.NewModuleAddress("distribution")
	feesAcc  = authtypes.NewModuleAddress(types.ModuleName)
	escrow   = authtypes.NewModuleAddress("collateral")
)

// ledger is a bank and a community pool in a store, so that a dropped cached
// context drops its changes too.
type ledger struct {
	store    corestore.KVStoreService
	blocked  map[string]bool
	disabled map[string]bool
	poolErr  error
	// onSend runs inside a send, as a denom's hook does.
	onSend func(ctx context.Context)
}

func (l *ledger) get(ctx context.Context, key string) sdkmath.Int {
	b, err := l.store.OpenKVStore(ctx).Get([]byte(key))
	if err != nil {
		panic(err)
	}
	if b == nil {
		return sdkmath.ZeroInt()
	}
	v, _ := sdkmath.NewIntFromString(string(b))
	return v
}

func (l *ledger) add(ctx context.Context, key string, by sdkmath.Int) error {
	v := l.get(ctx, key).Add(by)
	if v.IsNegative() {
		return errors.New("insufficient funds")
	}
	return l.store.OpenKVStore(ctx).Set([]byte(key), []byte(v.String()))
}

func (l *ledger) GetBalance(ctx context.Context, a sdk.AccAddress, denom string) sdk.Coin {
	return sdk.Coin{Denom: denom, Amount: l.get(ctx, a.String()+"/"+denom)}
}

func (l *ledger) SpendableCoin(ctx context.Context, a sdk.AccAddress, denom string) sdk.Coin {
	return l.GetBalance(ctx, a, denom)
}
func (l *ledger) HasSupply(context.Context, string) bool { return true }
func (l *ledger) BlockedAddr(a sdk.AccAddress) bool      { return l.blocked[a.String()] }
func (l *ledger) IsSendEnabledCoins(_ context.Context, coins ...sdk.Coin) error {
	for _, c := range coins {
		if l.disabled[c.Denom] {
			return errors.New("sends are disabled")
		}
	}
	return nil
}

func (l *ledger) SendCoins(ctx context.Context, from, to sdk.AccAddress, coins sdk.Coins) error {
	if l.onSend != nil {
		l.onSend(ctx)
	}
	for _, c := range coins {
		if err := l.add(ctx, from.String()+"/"+c.Denom, c.Amount.Neg()); err != nil {
			return err
		}
		if err := l.add(ctx, to.String()+"/"+c.Denom, c.Amount); err != nil {
			return err
		}
	}
	return nil
}

func (l *ledger) SendCoinsFromAccountToModule(ctx context.Context, from sdk.AccAddress, module string, coins sdk.Coins) error {
	return l.SendCoins(ctx, from, authtypes.NewModuleAddress(module), coins)
}

func (l *ledger) SendCoinsFromModuleToAccount(ctx context.Context, module string, to sdk.AccAddress, coins sdk.Coins) error {
	return l.SendCoins(ctx, authtypes.NewModuleAddress(module), to, coins)
}

func (l *ledger) Balance(ctx context.Context, denom string) (sdkmath.LegacyDec, error) {
	return sdkmath.LegacyNewDecFromInt(l.get(ctx, "pool/"+denom)), nil
}

func (l *ledger) FundCommunityPool(ctx context.Context, coins sdk.Coins, sender sdk.AccAddress) error {
	if l.poolErr != nil {
		return l.poolErr
	}
	if err := l.SendCoins(ctx, sender, pool, coins); err != nil {
		return err
	}
	for _, c := range coins {
		if err := l.add(ctx, "pool/"+c.Denom, c.Amount); err != nil {
			return err
		}
	}
	return nil
}

type fixture struct {
	*require.Assertions
	ctx     sdk.Context
	k       *keeper.Keeper
	msg     types.MsgServer
	qry     types.QueryServer
	bank    *ledger
	intents expected.Fees
	routes  expected.Fees
}

func newFixture(t *testing.T) *fixture {
	f := empty(t)
	g := types.DefaultGenesis()
	g.Params.NoticeBlocks, g.Params.Guardian = 10, guardian
	f.NoError(f.k.InitGenesis(f.ctx, *g))
	return f
}

func empty(t *testing.T) *fixture {
	t.Helper()
	keys := storetypes.NewKVStoreKeys(types.StoreKey, "bank")
	cdc := codec.NewProtoCodec(codectypes.NewInterfaceRegistry())
	bank := &ledger{
		store:    runtime.NewKVStoreService(keys["bank"]),
		blocked:  map[string]bool{escrow.String(): true, feesAcc.String(): true, pool.String(): true},
		disabled: map[string]bool{},
	}
	k := keeper.NewKeeper(cdc, runtime.NewKVStoreService(keys[types.StoreKey]), bank, bank, gov)
	ctx := testutil.DefaultContextWithKeys(keys, map[string]*storetypes.TransientStoreKey{}, nil).
		WithBlockHeight(100).WithBlockTime(time.Unix(1_800_000_000, 0))
	return &fixture{require.New(t), ctx, k, keeper.NewMsgServerImpl(k), keeper.NewQueryServerImpl(k), bank, k.For("intents"), k.For("routes")}
}

func (f *fixture) at(height int64) { f.ctx = f.ctx.WithBlockHeight(height) }

func (f *fixture) fund(who sdk.AccAddress, denom string, n int64) {
	f.NoError(f.bank.add(f.ctx, who.String()+"/"+denom, sdkmath.NewInt(n)))
}

func (f *fixture) balance(who sdk.AccAddress, denom string) int64 {
	return f.bank.GetBalance(f.ctx, who, denom).Amount.Int64()
}

func (f *fixture) inPool(denom string) int64 { return f.bank.get(f.ctx, "pool/"+denom).Int64() }

func trade(bps uint32, instance string, shares ...types.Share) types.Rule {
	return types.Rule{Module: "intents", Action: "trade", Instance: instance, Formula: types.Formula_FORMULA_SHARE, RateBps: bps, Denoms: []string{luna, usd}, Shares: shares}
}

func route(price int64) types.Rule {
	return types.Rule{Module: "routes", Action: "completion", Formula: types.Formula_FORMULA_FIXED, Fixed: sdk.NewCoins(sdk.NewInt64Coin(usd, price))}
}

// schedule sets rules and moves to the height where they are in force.
func (f *fixture) schedule(rules ...types.Rule) uint64 {
	active, err := f.qry.Schedule(f.ctx, &types.QueryScheduleRequest{})
	f.NoError(err)
	start := f.ctx.BlockHeight() + 10
	res, err := f.msg.SetSchedule(f.ctx, &types.MsgSetSchedule{Authority: gov, Schedule: types.Schedule{
		Predecessor: active.Active.Revision, EffectiveHeight: start, Rules: rules, Reference: "proposal/1",
	}})
	f.NoError(err)
	f.at(start)
	return res.Revision
}

func coin(denom string, n int64) sdk.Coin { return sdk.NewInt64Coin(denom, n) }

func terms(revision uint64, maxFee sdk.Coin, maxTotal int64) *types.Terms {
	return &types.Terms{Revision: revision, Action: "trade", MaxFee: maxFee, MaxTotal: sdkmath.NewInt(maxTotal), Expires: pledgeway.Deadline{Height: 1_000_000}}
}

func order(operation, fill string, basis sdk.Coin, t *types.Terms) types.Charge {
	return types.Charge{Action: "trade", Operation: operation, Fill: fill, Payer: trader, Basis: basis, Terms: t}
}

// roundTrip exports the state and loads it into a new chain at the same
// height with the same balances.
func (f *fixture) roundTrip(t *testing.T) *fixture {
	g, err := f.k.ExportGenesis(f.ctx)
	f.NoError(err)
	next := empty(t)
	next.ctx = next.ctx.WithBlockHeight(f.ctx.BlockHeight())
	it, err := f.bank.store.OpenKVStore(f.ctx).Iterator(nil, nil)
	f.NoError(err)
	for ; it.Valid(); it.Next() {
		f.NoError(next.bank.store.OpenKVStore(next.ctx).Set(it.Key(), it.Value()))
	}
	f.NoError(it.Close())
	f.NoError(next.k.InitGenesis(next.ctx, *g))
	again, err := next.k.ExportGenesis(next.ctx)
	f.NoError(err)
	f.Equal(g, again)
	return next
}
