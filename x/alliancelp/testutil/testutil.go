// Package testutil holds what the tests of the liquidity modules share: a bank
// and a community pool that keep their state in a store, so that a cached
// context discards it, and rules for a real x/policy.
package testutil

import (
	"context"
	"encoding/hex"
	"errors"
	"testing"

	"cosmossdk.io/collections"
	corestore "cosmossdk.io/core/store"
	sdkmath "cosmossdk.io/math"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/stretchr/testify/require"

	operationalrisktypes "github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	policykeeper "github.com/terra-money/core/v2/x/policy/keeper"
	policytypes "github.com/terra-money/core/v2/x/policy/types"
)

// Addr makes a readable test address.
func Addr(name string) string {
	b := make([]byte, 20)
	copy(b, name)
	return sdk.AccAddress(b).String()
}

// Coins makes coins from a string such as "5ua,7ub".
func Coins(s string) sdk.Coins {
	c, err := sdk.ParseCoinsNormalized(s)
	if err != nil {
		panic(err)
	}
	return c
}

// Bank moves balances and mints. It can be told to refuse.
type Bank struct {
	balances collections.Map[collections.Pair[string, string], sdkmath.Int]
	supply   collections.Map[string, sdkmath.Int]

	// Refuse is asked about every transfer.
	Refuse   func(from, to sdk.AccAddress, amt sdk.Coins) error
	Hook     func(ctx sdk.Context) error
	Disabled bool
	Blocked  map[string]bool
}

// NewBank keeps its balances in the store.
func NewBank(store corestore.KVStoreService) *Bank {
	sb := collections.NewSchemaBuilder(store)
	b := &Bank{
		balances: collections.NewMap(sb, collections.NewPrefix(1), "balances", collections.PairKeyCodec(collections.StringKey, collections.StringKey), sdk.IntValue),
		supply:   collections.NewMap(sb, collections.NewPrefix(2), "supply", collections.StringKey, sdk.IntValue),
		Blocked:  map[string]bool{},
	}
	if _, err := sb.Build(); err != nil {
		panic(err)
	}
	return b
}

func read[K any](ctx context.Context, m collections.Map[K, sdkmath.Int], key K) sdkmath.Int {
	v, err := m.Get(ctx, key)
	if errors.Is(err, collections.ErrNotFound) {
		return sdkmath.ZeroInt()
	} else if err != nil {
		panic(err)
	}
	return v
}

func (b *Bank) add(ctx context.Context, a sdk.AccAddress, denom string, v sdkmath.Int) error {
	next := b.GetBalance(ctx, a, denom).Amount.Add(v)
	if next.IsNegative() {
		return errors.New("insufficient funds")
	}
	return b.balances.Set(ctx, collections.Join(a.String(), denom), next)
}

func (b *Bank) issue(ctx context.Context, a sdk.AccAddress, denom string, v sdkmath.Int) error {
	if err := b.add(ctx, a, denom, v); err != nil {
		return err
	}
	return b.supply.Set(ctx, denom, read(ctx, b.supply, denom).Add(v))
}

// Give creates coins.
func (b *Bank) Give(ctx context.Context, to string, amt sdk.Coins) {
	for _, c := range amt {
		if err := b.issue(ctx, sdk.MustAccAddressFromBech32(to), c.Denom, c.Amount); err != nil {
			panic(err)
		}
	}
}

// Supply is all there is of a denom.
func (b *Bank) Supply(ctx context.Context, denom string) sdkmath.Int {
	return read(ctx, b.supply, denom)
}

func (b *Bank) GetBalance(ctx context.Context, a sdk.AccAddress, denom string) sdk.Coin {
	return sdk.Coin{Denom: denom, Amount: read(ctx, b.balances, collections.Join(a.String(), denom))}
}

func (b *Bank) SpendableCoin(ctx context.Context, a sdk.AccAddress, denom string) sdk.Coin {
	return b.GetBalance(ctx, a, denom)
}

func (b *Bank) HasSupply(ctx context.Context, denom string) bool {
	return b.Supply(ctx, denom).IsPositive()
}
func (b *Bank) BlockedAddr(a sdk.AccAddress) bool { return b.Blocked[a.String()] }

func (b *Bank) IsSendEnabledCoins(context.Context, ...sdk.Coin) error {
	if b.Disabled {
		return errors.New("sends are disabled")
	}
	return nil
}

func (b *Bank) SendCoins(ctx context.Context, from, to sdk.AccAddress, amt sdk.Coins) error {
	if b.Hook != nil {
		if err := b.Hook(sdk.UnwrapSDKContext(ctx)); err != nil {
			return err
		}
	}
	for _, c := range amt {
		if err := b.add(ctx, from, c.Denom, c.Amount.Neg()); err != nil {
			return err
		}
		if err := b.add(ctx, to, c.Denom, c.Amount); err != nil {
			return err
		}
	}
	// After the move, so that a caller that keeps the writes is caught.
	if b.Refuse != nil {
		return b.Refuse(from, to, amt)
	}
	return nil
}

func (b *Bank) SendCoinsFromAccountToModule(ctx context.Context, from sdk.AccAddress, module string, amt sdk.Coins) error {
	return b.SendCoins(ctx, from, authtypes.NewModuleAddress(module), amt)
}

func (b *Bank) SendCoinsFromModuleToAccount(ctx context.Context, module string, to sdk.AccAddress, amt sdk.Coins) error {
	return b.SendCoins(ctx, authtypes.NewModuleAddress(module), to, amt)
}

func (b *Bank) MintCoins(ctx context.Context, module string, amt sdk.Coins) error {
	return b.mint(ctx, module, amt, 1)
}

func (b *Bank) BurnCoins(ctx context.Context, module string, amt sdk.Coins) error {
	return b.mint(ctx, module, amt, -1)
}

func (b *Bank) mint(ctx context.Context, module string, amt sdk.Coins, sign int64) error {
	for _, c := range amt {
		if err := b.issue(ctx, authtypes.NewModuleAddress(module), c.Denom, c.Amount.MulRaw(sign)); err != nil {
			return err
		}
	}
	return nil
}

// CommunityPool keeps its coins in one account of the bank.
type CommunityPool struct {
	Bank *Bank
	Fail error
}

// Address holds the pool's coins.
func (CommunityPool) Address() sdk.AccAddress { return authtypes.NewModuleAddress("distribution") }

func (p *CommunityPool) FundCommunityPool(ctx context.Context, amount sdk.Coins, sender sdk.AccAddress) error {
	if err := p.Bank.SendCoins(ctx, sender, p.Address(), amount); err != nil {
		return err
	}
	return p.Fail
}

func (p *CommunityPool) DistributeFromFeePool(ctx context.Context, amount sdk.Coins, to sdk.AccAddress) error {
	if err := p.Bank.SendCoins(ctx, p.Address(), to, amount); err != nil {
		return err
	}
	return p.Fail
}

// Risk has no registered scopes, unless it is told to refuse.
type Risk struct {
	expected.OperationalRisk
	Fail error
}

func (r *Risk) AuthorizeAndConsume(sdk.Context, operationalrisktypes.Request) (operationalrisktypes.Operation, bool, error) {
	return operationalrisktypes.Operation{}, false, r.Fail
}

// RelaxationDelay is the delay of the rules that Limit writes.
const RelaxationDelay = 50

// Rules are first rules for a scope. The grantee may do the actions within the
// budgets: a capacity, and what comes back each block.
func Rules(scope, admin, grantee string, actions []string, budgets map[string][2]int64) policytypes.Rules {
	r := policytypes.Rules{
		Scope: scope, Admin: admin, Guardian: Addr("guardian"), Recovery: []string{Addr("recovery")}, RecoveryThreshold: 1,
		RelaxationDelayBlocks: RelaxationDelay,
		Grants:                []policytypes.Grant{{Principal: grantee, Actions: actions, MaxAmount: sdkmath.ZeroInt()}},
	}
	for denom, b := range budgets {
		r.Budgets = append(r.Budgets, policytypes.Budget{Denom: denom, Capacity: sdkmath.NewInt(b[0]), RefillPerBlock: sdkmath.NewInt(b[1])})
	}
	return r
}

// SetRules writes rules as their admin.
func SetRules(ctx sdk.Context, k *policykeeper.Keeper, r policytypes.Rules) error {
	_, err := policykeeper.NewMsgServerImpl(k).SetRules(ctx, &policytypes.MsgSetRules{Signer: r.Admin, Rules: r})
	return err
}

// Dump lists every key and value of the stores.
func Dump(t *testing.T, ctx sdk.Context, keys map[string]*storetypes.KVStoreKey) map[string]string {
	t.Helper()
	out := map[string]string{}
	for name, key := range keys {
		it := ctx.KVStore(key).Iterator(nil, nil)
		for ; it.Valid(); it.Next() {
			out[name+" "+hex.EncodeToString(it.Key())] = hex.EncodeToString(it.Value())
		}
		require.NoError(t, it.Close())
	}
	return out
}
