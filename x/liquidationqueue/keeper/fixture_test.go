package keeper_test

import (
	"strconv"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/runtime"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/liquidationqueue/keeper"
	"github.com/terra-money/core/v2/x/liquidationqueue/types"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	"github.com/terra-money/core/v2/x/pledgeway/markettest"
)

const (
	usd    = "uusd"
	gold   = "ugold"
	queue  = "acme/q1"
	mkt    = "acme/gold"
	lender = "marketrisk"
	delay  = 600
)

var (
	owner  = markettest.Account("owner")
	alice  = markettest.Account("alice")
	bob    = markettest.Account("bob")
	carol  = markettest.Account("carol")
	keep   = markettest.Account("keeper")
	seller = markettest.Account("seller")
	gov    = markettest.Account("gov")
)

func n(v int64) sdkmath.Int { return sdkmath.NewInt(v) }

type fixture struct {
	*require.Assertions
	t      *testing.T
	ctx    sdk.Context
	k      *keeper.Keeper
	bank   *markettest.Bank
	policy *markettest.Policy
	msg    types.MsgServer
	qry    types.QueryServer
	sale   expected.LiquidationQueue
	ops    int
}

func bare(t *testing.T) *fixture {
	ctx, keys := markettest.Stores(types.StoreKey, "bank")
	f := &fixture{Assertions: require.New(t), t: t, ctx: ctx, bank: markettest.NewBank(keys["bank"]), policy: markettest.NewPolicy(map[string]string{"acme": owner})}
	f.k = keeper.NewKeeper(markettest.Codec(), runtime.NewKVStoreService(keys[types.StoreKey]), f.bank, f.policy, gov)
	f.msg, f.qry, f.sale = keeper.NewMsgServerImpl(f.k), keeper.NewQueryServerImpl(f.k), f.k.For(lender)
	return f
}

func terms(discounts ...uint32) types.Terms {
	return types.Terms{
		Market: mkt, Handler: lender, CollateralDenom: gold, SettlementDenom: usd, DiscountsBps: discounts,
		ActivationDelaySeconds: delay, MinBid: n(1), MaxSlotsPerFill: uint32(len(discounts)),
	}
}

func setup(t *testing.T, terms types.Terms) *fixture {
	f := bare(t)
	f.NoError(f.k.InitGenesis(f.ctx, *types.DefaultGenesis()))
	for _, a := range []string{alice, bob, carol} {
		f.bank.Add(f.ctx, markettest.Addr(a), usd, n(1_000_000))
	}
	f.bank.Add(f.ctx, markettest.Addr(seller), gold, n(1_000_000))
	_, err := f.msg.CreateQueue(f.ctx, &types.MsgCreateQueue{Owner: owner, Id: queue, Terms: terms})
	f.NoError(err)
	return f
}

// advance begins a block some seconds later.
func (f *fixture) advance(seconds int64) {
	f.t.Helper()
	f.ctx = f.ctx.WithBlockHeight(f.ctx.BlockHeight() + 1).WithBlockTime(f.ctx.BlockTime().Add(time.Duration(seconds) * time.Second)).WithEventManager(sdk.NewEventManager())
	f.NoError(f.k.BeginBlocker(f.ctx))
}

func (f *fixture) op() string { f.ops++; return "op" + strconv.Itoa(f.ops) }

func (f *fixture) bid(bidder string, slot uint32, amount int64) uint64 {
	f.t.Helper()
	r, err := f.msg.PlaceBid(f.ctx, &types.MsgPlaceBid{Bidder: bidder, OperationId: f.op(), Queue: queue, Slot: slot, Amount: sdk.NewInt64Coin(usd, amount)})
	f.NoError(err)
	return r.Bid
}

func request(id string, price, collateral, target int64) expected.LiquidationSale {
	return expected.LiquidationSale{
		Queue: queue, Market: mkt, Liquidation: id, PriceNum: n(price), PriceDen: n(1), MaxCollateral: n(collateral),
		Target: n(target), MaxDiscountBps: 9_999, Liquidator: keep, ProceedsTo: markettest.Addr(seller),
	}
}

func (f *fixture) deliver(ctx sdk.Context, to sdk.AccAddress, c sdk.Coin) error {
	return f.bank.SendCoins(ctx, markettest.Addr(seller), to, sdk.NewCoins(c))
}

func (f *fixture) sell(req expected.LiquidationSale) (types.Fill, error) {
	return f.sale.Fill(f.ctx, req, f.deliver)
}

func (f *fixture) see(id uint64) (unspent, claimable int64) {
	f.t.Helper()
	r, err := f.qry.Bid(f.ctx, &types.QueryBidRequest{Queue: queue, Id: id})
	f.NoError(err)
	return r.Unspent.Int64(), r.Claimable.Int64()
}

func (f *fixture) claim(id uint64) (collateral, returned int64, err error) {
	r, err := f.msg.ClaimCollateral(f.ctx, &types.MsgClaimCollateral{Signer: keep, Queue: queue, Bid: id})
	if err != nil {
		return 0, 0, err
	}
	return r.Collateral.Int64(), r.Returned.Int64(), nil
}

func (f *fixture) of(who, denom string) int64 { return f.bank.Of(f.ctx, who, denom).Int64() }

// restart exports the state into a new module with the same balances.
func (f *fixture) restart() {
	f.t.Helper()
	g, err := f.k.ExportGenesis(f.ctx)
	f.NoError(err)
	next := bare(f.t)
	next.ctx = next.ctx.WithBlockHeight(f.ctx.BlockHeight()).WithBlockTime(f.ctx.BlockTime())
	f.bank.CopyTo(f.ctx, next.bank, next.ctx)
	f.NoError(next.k.InitGenesis(next.ctx, *g))
	again, err := next.k.ExportGenesis(next.ctx)
	f.NoError(err)
	f.Equal(g, again)
	next.ops = f.ops
	*f = *next
}
