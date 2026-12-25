// Package vaultstest gives tests a chain of real keepers over a bank that can
// fail, and prices that the test sets.
package vaultstest

import (
	"context"
	"errors"

	"cosmossdk.io/collections"
	corestore "cosmossdk.io/core/store"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

// CommunityPool is the account that FundCommunityPool pays.
const CommunityPool = "distribution"

// Bank keeps balances and supplies in its own store, so that a cached context
// discards them as it does the real bank's.
type Bank struct {
	Balances collections.Map[collections.Pair[string, string], sdkmath.Int]
	Supplies collections.Map[string, sdkmath.Int]
	// Fail is asked about every transfer after it was written.
	Fail func(from, to string, amount sdk.Coin) error
	// Hook runs within every transfer, like a denom's send hook.
	Hook     func(ctx sdk.Context, from, to string, amount sdk.Coin)
	Blocked  map[string]bool
	Disabled map[string]bool
	// Tax is lost from every transfer of a denom, which no caller expects.
	Tax map[string]int64
}

var (
	_ expected.Bank          = (*Bank)(nil)
	_ expected.DenomIssuance = (*Bank)(nil)
)

// NewBank keeps its balances in a store.
func NewBank(store corestore.KVStoreService) *Bank {
	sb := collections.NewSchemaBuilder(store)
	b := &Bank{
		Balances: collections.NewMap(sb, collections.NewPrefix(1), "balances", collections.PairKeyCodec(collections.StringKey, collections.StringKey), sdk.IntValue),
		Supplies: collections.NewMap(sb, collections.NewPrefix(2), "supplies", collections.StringKey, sdk.IntValue),
		Blocked:  map[string]bool{}, Disabled: map[string]bool{}, Tax: map[string]int64{},
	}
	if _, err := sb.Build(); err != nil {
		panic(err)
	}
	return b
}

// Amount is what an address has of a denom.
func (b *Bank) Amount(ctx context.Context, address, denom string) sdkmath.Int {
	v, err := b.Balances.Get(ctx, collections.Join(address, denom))
	if err != nil {
		return sdkmath.ZeroInt()
	}
	return v
}

func (b *Bank) add(ctx context.Context, address string, c sdk.Coin, sign int64) error {
	next := b.Amount(ctx, address, c.Denom).Add(c.Amount.MulRaw(sign))
	if next.IsNegative() {
		return errors.New("insufficient funds")
	}
	return b.Balances.Set(ctx, collections.Join(address, c.Denom), next)
}

func (b *Bank) supply(ctx context.Context, c sdk.Coin, sign int64) error {
	return b.Supplies.Set(ctx, c.Denom, b.GetSupply(ctx, c.Denom).Amount.Add(c.Amount.MulRaw(sign)))
}

// Give creates coins.
func (b *Bank) Give(ctx context.Context, address string, c sdk.Coin) {
	if err := errors.Join(b.add(ctx, address, c, 1), b.supply(ctx, c, 1)); err != nil {
		panic(err)
	}
}

func (b *Bank) SendCoins(ctx context.Context, from, to sdk.AccAddress, amounts sdk.Coins) error {
	for _, c := range amounts {
		arrives := c
		if tax := b.Tax[c.Denom]; tax > 0 {
			arrives.Amount = arrives.Amount.SubRaw(tax)
		}
		if err := errors.Join(b.add(ctx, from.String(), c, -1), b.add(ctx, to.String(), arrives, 1)); err != nil {
			return err
		}
		if b.Hook != nil {
			b.Hook(sdk.UnwrapSDKContext(ctx), from.String(), to.String(), c)
		}
		if b.Fail != nil {
			if err := b.Fail(from.String(), to.String(), c); err != nil {
				return err
			}
		}
	}
	return nil
}

func (b *Bank) SendCoinsFromAccountToModule(ctx context.Context, from sdk.AccAddress, module string, amounts sdk.Coins) error {
	return b.SendCoins(ctx, from, authtypes.NewModuleAddress(module), amounts)
}

func (b *Bank) SendCoinsFromModuleToAccount(ctx context.Context, module string, to sdk.AccAddress, amounts sdk.Coins) error {
	return b.SendCoins(ctx, authtypes.NewModuleAddress(module), to, amounts)
}

func (b *Bank) FundCommunityPool(ctx context.Context, amounts sdk.Coins, from sdk.AccAddress) error {
	return b.SendCoinsFromAccountToModule(ctx, from, CommunityPool, amounts)
}

func (b *Bank) MintCoins(ctx context.Context, module string, amounts sdk.Coins) error {
	for _, c := range amounts {
		if err := errors.Join(b.add(ctx, authtypes.NewModuleAddress(module).String(), c, 1), b.supply(ctx, c, 1)); err != nil {
			return err
		}
	}
	return nil
}

func (b *Bank) BurnCoins(ctx context.Context, module string, amounts sdk.Coins) error {
	for _, c := range amounts {
		if err := errors.Join(b.add(ctx, authtypes.NewModuleAddress(module).String(), c, -1), b.supply(ctx, c, -1)); err != nil {
			return err
		}
	}
	return nil
}

func (b *Bank) GetSupply(ctx context.Context, denom string) sdk.Coin {
	v, err := b.Supplies.Get(ctx, denom)
	if err != nil {
		v = sdkmath.ZeroInt()
	}
	return sdk.NewCoin(denom, v)
}

func (b *Bank) GetBalance(ctx context.Context, a sdk.AccAddress, denom string) sdk.Coin {
	return sdk.NewCoin(denom, b.Amount(ctx, a.String(), denom))
}

func (b *Bank) SpendableCoin(ctx context.Context, a sdk.AccAddress, denom string) sdk.Coin {
	return b.GetBalance(ctx, a, denom)
}

func (b *Bank) HasSupply(ctx context.Context, denom string) bool {
	return b.GetSupply(ctx, denom).IsPositive()
}
func (b *Bank) BlockedAddr(a sdk.AccAddress) bool { return b.Blocked[a.String()] }

func (b *Bank) IsSendEnabledCoins(_ context.Context, coins ...sdk.Coin) error {
	for _, c := range coins {
		if b.Disabled[c.Denom] {
			return errors.New("send disabled")
		}
	}
	return nil
}

// SetPrices is a local source of reference prices, as x/vaults expects them
// from a market data module.
type SetPrices map[[2]string]expected.ReferencePrice

var _ expected.ReferencePrices = SetPrices{}

// Set gives a pair the price mantissa/10^scale, observed at a time.
func (s SetPrices) Set(base, quote string, mantissa int64, scale uint32, observed int64) {
	s[[2]string{base, quote}] = expected.ReferencePrice{Mantissa: sdkmath.NewInt(mantissa), Scale: scale, ObservedUnixTime: observed}
}

func (s SetPrices) ReferencePrice(_ sdk.Context, base, quote string) (expected.ReferencePrice, error) {
	p, ok := s[[2]string{base, quote}]
	if !ok {
		return p, pledgeway.ErrNotFound
	}
	return p, nil
}
