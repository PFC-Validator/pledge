package vaultstest

import (
	"encoding/hex"
	"fmt"
	"testing"
	"time"

	corestore "cosmossdk.io/core/store"
	sdkmath "cosmossdk.io/math"
	codectestutil "github.com/cosmos/cosmos-sdk/codec/testutil"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	"github.com/cosmos/cosmos-sdk/runtime"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	collateralkeeper "github.com/terra-money/core/v2/x/collateral/keeper"
	collateral "github.com/terra-money/core/v2/x/collateral/types"
	operationalriskkeeper "github.com/terra-money/core/v2/x/operationalrisk/keeper"
	operationalrisk "github.com/terra-money/core/v2/x/operationalrisk/types"
	policykeeper "github.com/terra-money/core/v2/x/policy/keeper"
	policy "github.com/terra-money/core/v2/x/policy/types"
	"github.com/terra-money/core/v2/x/vaults/keeper"
	"github.com/terra-money/core/v2/x/vaults/types"
)

// The chain's fixed names.
const (
	ChainID = "Pledgeway-1"
	USD     = "utestusd"
	LUNA    = "utestluna"
	PoolID  = "desk/fund"
	// Start is the time of the first block.
	Start = 1_000_000
)

var stores = []string{types.StoreKey, collateral.StoreKey, policy.StoreKey, operationalrisk.StoreKey, "bank"}

// Account is a test account.
type Account struct {
	Key  *secp256k1.PrivKey
	Addr string
}

// NewAccount makes the account of a name.
func NewAccount(name string) Account {
	key := secp256k1.GenPrivKeyFromSecret([]byte(name))
	return Account{key, sdk.AccAddress(key.PubKey().Address()).String()}
}

var (
	Manager  = NewAccount("manager").Addr
	Alice    = NewAccount("alice").Addr
	Bob      = NewAccount("bob").Addr
	Mallory  = NewAccount("mallory").Addr
	Borrower = NewAccount("borrower").Addr
	Guardian = NewAccount("guardian").Addr
	Recovery = NewAccount("recovery").Addr
	Gov      = NewAccount("gov").Addr
)

// Chain runs the real policy and collateral keepers around x/vaults.
type Chain struct {
	testing.TB
	Ctx     sdk.Context
	keys    map[string]*storetypes.KVStoreKey
	Bank    *Bank
	Prices  SetPrices
	Policy  *policykeeper.Keeper
	Custody *collateralkeeper.Keeper
	Keeper  *keeper.Keeper
	Msg     types.MsgServer
	Query   types.QueryServer
	ops     int
}

// Bare is a set of keepers without state.
func Bare(t testing.TB) *Chain {
	t.Helper()
	f := &Chain{TB: t, keys: storetypes.NewKVStoreKeys(stores...), Prices: SetPrices{}}
	f.Ctx = testutil.DefaultContextWithKeys(f.keys, nil, nil).
		WithChainID(ChainID).WithBlockHeight(1).WithBlockTime(time.Unix(Start, 0)).WithTxBytes([]byte("tx"))
	f.Wire()
	return f
}

// Wire builds the keepers over the stores there are, as a restart does.
func (f *Chain) Wire() {
	cdc := codectestutil.CodecOptions{}.NewCodec()
	at := func(name string) corestore.KVStoreService { return runtime.NewKVStoreService(f.keys[name]) }
	f.Bank = NewBank(at("bank"))
	f.Policy = policykeeper.NewKeeper(cdc, at(policy.StoreKey), Gov)
	f.Custody = collateralkeeper.NewKeeper(cdc, at(collateral.StoreKey), f.Bank, f.Policy,
		operationalriskkeeper.NewKeeper(cdc, at(operationalrisk.StoreKey), f.Policy, Gov).For(collateral.ModuleName, 1), Gov)
	f.Keeper = keeper.NewKeeper(cdc, at(types.StoreKey), f.Bank, keeper.CollateralCustody(f.Custody), f.Prices, f.Bank,
		f.Policy, policykeeper.NewMsgServerImpl(f.Policy), Gov)
	f.Msg, f.Query = keeper.NewMsgServerImpl(f.Keeper), keeper.NewQueryServerImpl(f.Keeper)
}

// New is a chain on which the manager owns the namespace "desk".
func New(t testing.TB) *Chain {
	t.Helper()
	f := Bare(t)
	require.NoError(t, f.Policy.InitGenesis(f.Ctx, *policy.DefaultGenesis()))
	require.NoError(t, f.Custody.InitGenesis(f.Ctx, *collateral.DefaultGenesis()))
	require.NoError(t, f.Keeper.InitGenesis(f.Ctx, *types.DefaultGenesis()))
	_, err := policykeeper.NewMsgServerImpl(f.Policy).CreateNamespace(f.Ctx, &policy.MsgCreateNamespace{Owner: Manager, Name: "desk"})
	require.NoError(t, err)
	return f
}

// Restart exports every module and imports it into new stores.
func (f *Chain) Restart() {
	f.Helper()
	rules, err := f.Policy.ExportGenesis(f.Ctx)
	require.NoError(f, err)
	escrow, err := f.Custody.ExportGenesis(f.Ctx)
	require.NoError(f, err)
	pools, err := f.Keeper.ExportGenesis(f.Ctx)
	require.NoError(f, err)
	next := Bare(f.TB)
	next.Ctx = next.Ctx.WithBlockHeight(f.Ctx.BlockHeight()).WithBlockTime(f.Ctx.BlockTime())
	it := f.Ctx.KVStore(f.keys["bank"]).Iterator(nil, nil)
	for ; it.Valid(); it.Next() {
		next.Ctx.KVStore(next.keys["bank"]).Set(it.Key(), it.Value())
	}
	require.NoError(f, it.Close())
	require.NoError(f, next.Policy.InitGenesis(next.Ctx, *rules))
	require.NoError(f, next.Custody.InitGenesis(next.Ctx, *escrow))
	require.NoError(f, next.Keeper.InitGenesis(next.Ctx, *pools))
	again, err := next.Keeper.ExportGenesis(next.Ctx)
	require.NoError(f, err)
	require.Equal(f, pools, again)
	f.Ctx, f.keys = next.Ctx, next.keys
	f.Wire()
}

// SimpleTerms are those of a pool that only holds its own denom.
func SimpleTerms() types.Terms {
	return types.Terms{Denom: USD, MaxAssets: sdkmath.NewInt(1_000_000_000_000), MinDeposit: sdkmath.NewInt(1), MaxDailyTrade: sdkmath.ZeroInt()}
}

// LendingTerms add loans of up to 80 percent at 10 percent a year.
func LendingTerms() types.Terms {
	t := SimpleTerms()
	t.ExitDelaySeconds, t.MaxUtilizationBps, t.RateBps, t.GraceSeconds, t.RecoverySeconds = 100, 8_000, 1_000, 1_000, 10_000
	return t
}

// BasketTerms add LUNA of up to half the pool.
func BasketTerms() types.Terms {
	t := SimpleTerms()
	t.ExitDelaySeconds, t.MaxSlippageBps, t.MaxDailyTrade = 100, 100, sdkmath.NewInt(1_000_000)
	t.Holdings = []types.HoldingTerms{{Denom: LUNA, MaxWeightBps: 5_000, MaxPriceAgeSeconds: 60}}
	return t
}

// Create opens a pool.
func (f *Chain) Create(id string, terms types.Terms) {
	f.Helper()
	_, err := f.Msg.CreatePool(f.Ctx, &types.MsgCreatePool{Manager: Manager, Id: id, Terms: terms})
	require.NoError(f, err)
}

// Op is a new operation ID.
func (f *Chain) Op() string {
	f.ops++
	return fmt.Sprintf("op-%d", f.ops)
}

// Give creates coins of the pools' denom.
func (f *Chain) Give(to string, amount int64) { f.Bank.Give(f.Ctx, to, sdk.NewInt64Coin(USD, amount)) }

// Deposit puts in an amount without a bound.
func (f *Chain) Deposit(owner, pool string, amount int64) (*types.MsgDepositResponse, error) {
	return f.Msg.Deposit(f.Ctx, &types.MsgDeposit{
		Owner: owner, OperationId: f.Op(), Pool: pool, Amount: sdk.NewInt64Coin(USD, amount), MinShares: sdkmath.ZeroInt(),
	})
}

// Redeem gives up shares without a bound.
func (f *Chain) Redeem(owner, pool string, shares sdkmath.Int) (*types.MsgRedeemResponse, error) {
	return f.Msg.Redeem(f.Ctx, &types.MsgRedeem{Owner: owner, OperationId: f.Op(), Pool: pool, Shares: shares, MinAmount: sdkmath.ZeroInt()})
}

// Balance is what an account has of the pools' denom.
func (f *Chain) Balance(address string) int64 { return f.Bank.Amount(f.Ctx, address, USD).Int64() }

// Shares is what an owner has in a pool, locked or not.
func (f *Chain) Shares(owner, pool string) sdkmath.Int {
	f.Helper()
	res, err := f.Query.Shares(f.Ctx, &types.QuerySharesRequest{Pool: pool, Owner: owner})
	require.NoError(f, err)
	return res.Shares.Amount
}

// Pool queries a pool at the block's time.
func (f *Chain) Pool(id string) *types.QueryPoolResponse {
	f.Helper()
	res, err := f.Query.Pool(f.Ctx, &types.QueryPoolRequest{Id: id})
	require.NoError(f, err)
	return res
}

// Request queries a request.
func (f *Chain) Request(pool string, id uint64) types.Request {
	f.Helper()
	res, err := f.Query.Request(f.Ctx, &types.QueryRequestRequest{Pool: pool, Id: id})
	require.NoError(f, err)
	return res.Request
}

// EndBlock ends the block and begins one that is some seconds later.
func (f *Chain) EndBlock(seconds int64) {
	f.Helper()
	require.NoError(f, f.Keeper.EndBlocker(f.Ctx))
	f.Ctx = f.Ctx.WithBlockHeight(f.Ctx.BlockHeight() + 1).WithBlockTime(f.Ctx.BlockTime().Add(time.Duration(seconds) * time.Second))
}

// Now is the block's time.
func (f *Chain) Now() int64 { return f.Ctx.BlockTime().Unix() }

// Sound requires that every record agrees with the others and the money.
func (f *Chain) Sound() {
	f.Helper()
	message, broken := f.Keeper.Invariant(f.Ctx)
	require.False(f, broken, message)
	message, broken = f.Custody.Invariant(f.Ctx)
	require.False(f, broken, message)
}

// Dump lists every key and value of every store.
func (f *Chain) Dump() []string {
	var out []string
	for _, name := range stores {
		it := f.Ctx.KVStore(f.keys[name]).Iterator(nil, nil)
		for ; it.Valid(); it.Next() {
			out = append(out, name+" "+hex.EncodeToString(it.Key())+"="+hex.EncodeToString(it.Value()))
		}
		require.NoError(f, it.Close())
	}
	return out
}

// Refused requires that do fails with want and leaves every store and the
// events as they were, although the context is not discarded.
func (f *Chain) Refused(want error, do func() error) {
	f.Helper()
	before, events := f.Dump(), len(f.Ctx.EventManager().Events())
	err := do()
	require.Error(f, err)
	if want != nil {
		require.ErrorIs(f, err, want)
	}
	require.Equal(f, before, f.Dump(), "a refused operation left writes behind")
	require.Len(f, f.Ctx.EventManager().Events(), events)
}
