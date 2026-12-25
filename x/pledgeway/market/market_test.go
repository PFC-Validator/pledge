package market_test

import (
	"errors"
	"testing"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/query"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/market"
	"github.com/terra-money/core/v2/x/pledgeway/markettest"
)

func TestEscrow(t *testing.T) {
	ctx, keys := markettest.Stores("bank")
	bank := markettest.NewBank(keys["bank"])
	e, alice := market.NewEscrow(bank, "module"), markettest.Addr(markettest.Account("alice"))
	bank.Add(ctx, alice, "uusd", sdkmath.NewInt(100))
	coin := sdk.NewInt64Coin("uusd", 60)
	// try discards what a failed transfer did, as its caller has to.
	try := func(do func(ctx sdk.Context) error) error { return market.Atomic(ctx, do) }
	receive := func(ctx sdk.Context) error { return e.Receive(ctx, "a", alice, coin) }

	require.NotEqual(t, e.Address("a"), e.Address("b"))
	require.NotEqual(t, e.Address("a"), market.NewEscrow(bank, "other").Address("a"))
	bank.Short = 1
	require.ErrorIs(t, try(receive), pledgeway.ErrInsufficient)
	bank.Short = 0
	bank.Disabled = true
	require.Error(t, try(receive))
	bank.Disabled = false
	bank.Hook = func(ctx sdk.Context) error { return e.Receive(ctx, "b", alice, sdk.NewInt64Coin("uusd", 1)) }
	require.ErrorIs(t, try(receive), pledgeway.ErrState)
	bank.Hook = nil
	require.Equal(t, sdkmath.NewInt(100), bank.Of(ctx, alice.String(), "uusd"))

	require.NoError(t, try(receive))
	require.ErrorIs(t, try(receive), pledgeway.ErrInsufficient)
	require.NoError(t, e.Backed(ctx, "a", "uusd", coin.Amount))
	require.ErrorIs(t, e.Backed(ctx, "a", "uusd", coin.Amount.AddRaw(1)), pledgeway.ErrInsufficient)
	require.ErrorIs(t, try(func(ctx sdk.Context) error { return e.Pay(ctx, "b", alice, coin) }), pledgeway.ErrInsufficient)
	bank.Blocked = alice.String()
	require.Error(t, try(func(ctx sdk.Context) error { return e.Pay(ctx, "a", alice, coin) }))
	bank.Blocked = ""
	require.NoError(t, try(func(ctx sdk.Context) error { return e.Pay(ctx, "a", alice, coin) }))
	require.True(t, e.Held(ctx, "a", "uusd").IsZero())

	send := func(amount int64) func(sdk.Context) error {
		return func(ctx sdk.Context) error {
			return bank.SendCoins(ctx, alice, e.Address("a"), sdk.NewCoins(sdk.NewInt64Coin("uusd", amount)))
		}
	}
	require.ErrorIs(t, try(func(ctx sdk.Context) error { return e.Expect(ctx, "a", coin, send(59)) }), pledgeway.ErrInsufficient)
	require.NoError(t, try(func(ctx sdk.Context) error { return e.Expect(ctx, "a", coin, send(60)) }))
}

func TestPrice(t *testing.T) {
	ctx, _ := markettest.Stores("unused")
	prices := markettest.NewPrices()
	now := ctx.BlockTime().Unix()
	read := func(maxAge, notBefore int64) error {
		_, err := market.Price(ctx, prices, "a", "b", maxAge, notBefore)
		return err
	}
	held := func(reason string, err error) {
		t.Helper()
		require.ErrorIs(t, err, pledgeway.ErrHeld)
		require.Equal(t, []string{reason}, pledgeway.Reasons(err))
	}
	held(market.ReasonPriceMissing, read(60, 0))
	prices.Set(ctx, "a", "b", 5, 1)
	require.NoError(t, read(60, now))
	held(market.ReasonPriceStale, read(60, now+1))
	q := prices.Quotes["a b"]
	q.ObservedUnixTime = now - 60
	prices.Quotes["a b"] = q
	require.NoError(t, read(60, 0))
	held(market.ReasonPriceStale, read(59, 0))
	q.ObservedUnixTime = now + 1
	prices.Quotes["a b"] = q
	held(market.ReasonPriceInvalid, read(60, 0))
	prices.Set(ctx, "a", "b", 0, 1)
	held(market.ReasonPriceInvalid, read(60, 0))
	prices.Set(ctx, "a", "b", 1, market.MaxScale+1)
	held(market.ReasonPriceInvalid, read(60, 0))
	prices.Errors["a b"] = pledgeway.ErrHeld
	held(market.ReasonPriceDisputed, read(60, 0))
	broken := errors.New("broken")
	prices.Errors["a b"] = broken
	require.ErrorIs(t, read(60, 0), broken)
}

func TestPayoutAsksTheChainAlone(t *testing.T) {
	ctx, _ := markettest.Stores("unused")
	policy, alice := markettest.NewPolicy(nil), markettest.Account("alice")
	pay := func(amount int64) error {
		return market.Payout(ctx, policy, "pool.exit", alice, alice, sdk.NewInt64Coin("uusd", amount))
	}
	policy.Refuse[pledgeway.ChainScope] = pledgeway.ErrHeld
	require.ErrorIs(t, pay(1), pledgeway.ErrHeld)
	require.NoError(t, pay(0))
	policy.Refuse = map[string]error{"acme": pledgeway.ErrNotAllowed}
	require.NoError(t, pay(1))
}

func TestPageAndAnswer(t *testing.T) {
	require.Equal(t, uint64(10), market.Page(nil, 10).Limit)
	p := market.Page(&query.PageRequest{Limit: 11, CountTotal: true}, 10)
	require.Equal(t, uint64(10), p.Limit)
	require.False(t, p.CountTotal)
	require.Equal(t, uint64(3), market.Page(&query.PageRequest{Limit: 3}, 10).Limit)
	_, err := market.Answer(&struct{}{}, pledgeway.ErrNotFound)
	require.Equal(t, codes.NotFound, status.Code(err))
}
