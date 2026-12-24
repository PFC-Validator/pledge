package keeper_test

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"cosmossdk.io/collections"
	sdkmath "cosmossdk.io/math"
	codectestutil "github.com/cosmos/cosmos-sdk/codec/testutil"
	"github.com/cosmos/cosmos-sdk/runtime"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdktestutil "github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/alliancelp/keeper"
	"github.com/terra-money/core/v2/x/alliancelp/testutil"
	"github.com/terra-money/core/v2/x/alliancelp/types"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	policykeeper "github.com/terra-money/core/v2/x/policy/keeper"
	policytypes "github.com/terra-money/core/v2/x/policy/types"
)

const (
	account = "acme/main"
	book    = "acme/book"
)

var (
	coins    = testutil.Coins
	gov      = testutil.Addr("gov")
	owner    = testutil.Addr("owner")
	admin    = testutil.Addr("admin")
	manager  = testutil.Addr("manager")
	funder   = testutil.Addr("funder")
	treasury = testutil.Addr("treasury")
	trader   = testutil.Addr("trader")
	stranger = testutil.Addr("stranger")
)

// incentives stands for x/incentives.
type incentives struct {
	bank *testutil.Bank
	fail error
	legs map[string]sdk.Coin
	take int64 // how much more it takes than it says
}

var incentiveAddress = sdk.MustAccAddressFromBech32(testutil.Addr("incentives"))

func (i *incentives) ReceiveHarvest(ctx sdk.Context, from sdk.AccAddress, _, leg string, amount sdk.Coin) error {
	if err := i.bank.SendCoins(ctx, from, incentiveAddress, sdk.NewCoins(amount.AddAmount(sdkmath.NewInt(i.take)))); err != nil {
		return err
	}
	if i.fail == nil {
		i.legs[leg] = amount
	}
	return i.fail
}

type fixture struct {
	*testing.T
	ctx        sdk.Context
	keys       map[string]*storetypes.KVStoreKey
	bank       *testutil.Bank
	pool       *testutil.CommunityPool
	risk       *testutil.Risk
	policy     *policykeeper.Keeper
	incentives *incentives
	k          *keeper.Keeper
	msg        types.MsgServer
	query      types.QueryServer
	ops        int
}

func bare(t *testing.T) *fixture {
	t.Helper()
	keys := storetypes.NewKVStoreKeys(types.StoreKey, "bank", policytypes.StoreKey)
	f := &fixture{T: t, keys: keys, risk: &testutil.Risk{}}
	f.ctx = sdktestutil.DefaultContextWithKeys(keys, nil, nil).WithBlockHeight(10).WithBlockTime(time.Unix(1_000, 0))
	f.bank = testutil.NewBank(runtime.NewKVStoreService(keys["bank"]))
	f.pool = &testutil.CommunityPool{Bank: f.bank}
	cdc := codectestutil.CodecOptions{}.NewCodec()
	f.policy = policykeeper.NewKeeper(cdc, runtime.NewKVStoreService(keys[policytypes.StoreKey]), gov)
	f.incentives = &incentives{bank: f.bank, legs: map[string]sdk.Coin{}}
	f.k = keeper.NewKeeper(cdc, runtime.NewKVStoreService(keys[types.StoreKey]), f.bank, f.pool, f.policy, f.risk, gov)
	f.k.EnableSimulatedVenue(f.bank)
	f.k.SetIncentives(f.incentives)
	f.msg, f.query = keeper.NewMsgServerImpl(f.k), keeper.NewQueryServerImpl(f.k)
	require.NoError(t, f.policy.InitGenesis(f.ctx, *policytypes.DefaultGenesis()))
	return f
}

// newFixture has a pool of 1,000,000uaa and 4,000,000ubb of the fee mode, as
// venue "acme/book", an account with 100,000uaa and 400,000ubb, and rules that
// let the manager use half of it.
func newFixture(t *testing.T, mode types.FeeMode) *fixture {
	t.Helper()
	f := bare(t)
	require.NoError(t, f.k.InitGenesis(f.ctx, *types.DefaultGenesis()))
	f.bank.Give(f.ctx, stranger, coins("1000000000000uaa,1000000000000ubb"))
	f.bank.Give(f.ctx, trader, coins("1000000000000uaa,1000000000000ubb"))
	f.bank.Give(f.ctx, funder, coins("1000000000uaa,1000000000ubb"))
	f.bank.Give(f.ctx, f.pool.Address().String(), coins("1000000uaa,1000000ubb"))
	_, err := policykeeper.NewMsgServerImpl(f.policy).CreateNamespace(f.ctx, &policytypes.MsgCreateNamespace{Owner: owner, Name: "acme"})
	require.NoError(t, err)
	f.venue("book", mode)
	f.ok(nil, f.k.OpenAccount(f.ctx, types.Account{Id: account, Owner: owner, Admin: admin, Funders: []string{funder}}, returnAll()))
	f.position(book, map[string][2]int64{"uaa": {50_000, 0}, "ubb": {200_000, 0}})
	f.fund("100000uaa,400000ubb")
	return f
}

func returnAll() types.Terms { return types.Terms{ReturnTo: treasury, TreasuryBps: 10_000} }

func splitTerms() types.Terms {
	return types.Terms{ReturnTo: treasury, TreasuryBps: 6_000, RetainedBps: 2_500, IncentiveBps: 1_500, IncentiveProgram: "acme/rewards"}
}

func (f *fixture) venue(name string, mode types.FeeMode) {
	f.Helper()
	f.ok(f.msg.CreateSimulatedPool(f.ctx, &types.MsgCreateSimulatedPool{Authority: gov, Id: name, DenomA: "uaa", DenomB: "ubb", FeeBps: 100, FeeMode: mode}))
	f.ok(f.msg.SimulatedProvide(f.ctx, &types.MsgSimulatedProvide{Provider: stranger, Pool: name, Max: coins("1000000uaa,4000000ubb")}))
	f.ok(f.msg.RegisterVenue(f.ctx, &types.MsgRegisterVenue{Authority: gov, Id: "acme/" + name, Kind: types.SimulatedKind, Pool: name}))
}

func (f *fixture) position(venue string, budgets map[string][2]int64) {
	f.Helper()
	p, err := f.k.OpenPosition(f.ctx, account, venue)
	f.ok(p, err)
	require.NoError(f, testutil.SetRules(f.ctx, f.policy, testutil.Rules(p.Scope, owner, manager, []string{expected.ActionProvide}, budgets)))
}

func (f *fixture) op() string {
	f.ops++
	return fmt.Sprintf("op-%d", f.ops)
}

func (f *fixture) fund(amount string) {
	f.Helper()
	f.ok(f.msg.Fund(f.ctx, &types.MsgFund{Funder: funder, OperationId: f.op(), Account: account, Amount: coins(amount)}))
}

func (f *fixture) move(venue string) expected.LiquidityMove {
	return expected.LiquidityMove{Account: account, Venue: venue, Operation: f.op(), Principal: manager, Signer: stranger}
}

func (f *fixture) provide(max string) types.Lot {
	f.Helper()
	lot, err := f.k.Provide(f.ctx, f.move(book), coins(max))
	f.ok(lot, err)
	return lot
}

func (f *fixture) swap(in string) sdk.Coin {
	f.Helper()
	res, err := f.msg.SimulatedSwap(f.ctx, &types.MsgSimulatedSwap{Trader: trader, Pool: "book", Input: coins(in)[0], MinOutput: sdkmath.OneInt()})
	f.ok(res, err)
	return res.Output
}

// trade makes fees both ways, which leaves the price about where it was.
func (f *fixture) trade(rounds int) {
	f.Helper()
	for range rounds {
		f.swap(f.swap("100000uaa").String())
	}
}

func (f *fixture) balance(denom string) types.Balance {
	f.Helper()
	b, err := f.k.GetBalance(f.ctx, account, denom)
	require.NoError(f, err)
	return b
}

func (f *fixture) held(who, denom string) int64 {
	return f.bank.GetBalance(f.ctx, sdk.MustAccAddressFromBech32(who), denom).Amount.Int64()
}

func (f *fixture) pos() types.Position {
	f.Helper()
	p, err := f.k.GetPosition(f.ctx, account, book)
	require.NoError(f, err)
	return p
}

func (f *fixture) nextHarvest() uint64 {
	f.Helper()
	a, err := f.k.GetAccount(f.ctx, account)
	require.NoError(f, err)
	return a.NextHarvest
}

// uncollected is what the claimable pool still owes the account in fees.
func (f *fixture) uncollected() [2]int64 {
	f.Helper()
	h, err := f.k.SimulatedHolders.Get(f.ctx, collections.Join("book", types.CustodyAddress(account).String()))
	if errors.Is(err, collections.ErrNotFound) {
		return [2]int64{}
	}
	require.NoError(f, err)
	p, err := f.k.SimulatedPools.Get(f.ctx, "book")
	require.NoError(f, err)
	owed := func(credit, was, is sdkmath.Int) int64 {
		return credit.Add(h.Shares.Mul(is.Sub(was))).Quo(sdkmath.NewIntFromBigInt(types.Scale)).Int64()
	}
	return [2]int64{owed(h.CreditA, h.ClaimIndexA, p.ClaimIndexA), owed(h.CreditB, h.ClaimIndexB, p.ClaimIndexB)}
}

// failClaim makes the pool's next payment fail, which in a withdrawal is that
// of the fees.
func (f *fixture) failClaim(how func() error) {
	first := true
	f.bank.Refuse = func(from, _ sdk.AccAddress, _ sdk.Coins) error {
		if !first || !from.Equals(types.SimulatedPoolAddress("book")) {
			return nil
		}
		first = false
		return how()
	}
}

func (f *fixture) ok(_ any, err error) {
	f.Helper()
	require.NoError(f, err)
	f.sound()
}

func (f *fixture) sound() {
	f.Helper()
	msg, broken := f.k.Invariant(f.ctx)
	require.False(f, broken, msg)
}

// refused requires that do fails with want and leaves every store as it was.
func (f *fixture) refused(want error, do func() (any, error)) {
	f.Helper()
	before := testutil.Dump(f.T, f.ctx, f.keys)
	_, err := do()
	require.Error(f, err)
	if want != nil {
		require.ErrorIs(f, err, want)
	}
	require.Equal(f, before, testutil.Dump(f.T, f.ctx, f.keys), "a refused operation left writes behind")
}
