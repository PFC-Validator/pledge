// Package markettest has simulated surroundings for the tests of the market
// modules. Nothing outside of tests may use it.
package markettest

import (
	"context"
	"errors"
	"testing"
	"time"

	"cosmossdk.io/collections"
	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/runtime"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	policytypes "github.com/terra-money/core/v2/x/policy/types"
)

// ChainID is the fixture's chain.
const ChainID = "Pledgeway-1"

// Account makes an address out of a name of at most 20 bytes.
func Account(name string) string {
	return sdk.AccAddress(append([]byte(name), make([]byte, 20-len(name))...)).String()
}

// Addr parses an address that is known to be good.
func Addr(s string) sdk.AccAddress { return sdk.MustAccAddressFromBech32(s) }

// Codec returns an empty protobuf codec.
func Codec() codec.Codec { return codec.NewProtoCodec(codectypes.NewInterfaceRegistry()) }

// Stores opens a store for each name, all under one context.
func Stores(names ...string) (sdk.Context, map[string]*storetypes.KVStoreKey) {
	keys := storetypes.NewKVStoreKeys(names...)
	ctx := testutil.DefaultContextWithKeys(keys, map[string]*storetypes.TransientStoreKey{}, map[string]*storetypes.MemoryStoreKey{})
	return ctx.WithChainID(ChainID).WithBlockHeight(100).WithBlockTime(time.Unix(1_800_000_000, 0)).WithEventManager(sdk.NewEventManager()), keys
}

// Bank is a simulated bank. It keeps balances in a store of its own, so that a
// cached context discards them as it does the real one's.
type Bank struct {
	balances collections.Map[collections.Pair[string, string], sdkmath.Int]

	Blocked  string
	Disabled bool
	// Fail is returned by a send to this address after the coins moved.
	Fail map[string]error
	// Short is how much less than sent arrives.
	Short int64
	Hook  func(ctx sdk.Context) error
}

var _ expected.Bank = (*Bank)(nil)

func NewBank(key *storetypes.KVStoreKey) *Bank {
	sb := collections.NewSchemaBuilder(runtime.NewKVStoreService(key))
	b := &Bank{Fail: map[string]error{}, balances: collections.NewMap(sb, collections.NewPrefix(1), "balances",
		collections.PairKeyCodec(collections.StringKey, collections.StringKey), sdk.IntValue)}
	if _, err := sb.Build(); err != nil {
		panic(err)
	}
	return b
}

// Add changes a balance out of nothing.
func (b *Bank) Add(ctx context.Context, a sdk.AccAddress, denom string, amount sdkmath.Int) {
	if err := b.balances.Set(ctx, collections.Join(a.String(), denom), b.GetBalance(ctx, a, denom).Amount.Add(amount)); err != nil {
		panic(err)
	}
}

// Total sums a denom over every account.
func (b *Bank) Total(ctx context.Context, denom string) sdkmath.Int {
	sum := sdkmath.ZeroInt()
	if err := b.balances.Walk(ctx, nil, func(k collections.Pair[string, string], v sdkmath.Int) (bool, error) {
		if k.K2() == denom {
			sum = sum.Add(v)
		}
		return false, nil
	}); err != nil {
		panic(err)
	}
	return sum
}

// Of is a balance by name.
func (b *Bank) Of(ctx context.Context, account, denom string) sdkmath.Int {
	return b.GetBalance(ctx, Addr(account), denom).Amount
}

// CopyTo moves every balance to another bank, for a restart.
func (b *Bank) CopyTo(ctx context.Context, other *Bank, to context.Context) {
	if err := b.balances.Walk(ctx, nil, func(k collections.Pair[string, string], v sdkmath.Int) (bool, error) {
		return false, other.balances.Set(to, k, v)
	}); err != nil {
		panic(err)
	}
}

func (b *Bank) GetBalance(ctx context.Context, a sdk.AccAddress, denom string) sdk.Coin {
	v, err := b.balances.Get(ctx, collections.Join(a.String(), denom))
	if errors.Is(err, collections.ErrNotFound) {
		v = sdkmath.ZeroInt()
	} else if err != nil {
		panic(err)
	}
	return sdk.Coin{Denom: denom, Amount: v}
}

func (b *Bank) SpendableCoin(ctx context.Context, a sdk.AccAddress, denom string) sdk.Coin {
	return b.GetBalance(ctx, a, denom)
}
func (b *Bank) HasSupply(ctx context.Context, denom string) bool {
	return b.Total(ctx, denom).IsPositive()
}
func (b *Bank) BlockedAddr(a sdk.AccAddress) bool { return a.String() == b.Blocked }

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
		if b.GetBalance(ctx, from, c.Denom).Amount.LT(c.Amount) {
			return errors.New("insufficient funds")
		}
		b.Add(ctx, from, c.Denom, c.Amount.Neg())
		b.Add(ctx, to, c.Denom, c.Amount.SubRaw(b.Short))
	}
	return b.Fail[to.String()]
}

func (b *Bank) SendCoinsFromAccountToModule(ctx context.Context, from sdk.AccAddress, module string, amt sdk.Coins) error {
	return b.SendCoins(ctx, from, authtypes.NewModuleAddress(module), amt)
}

func (b *Bank) SendCoinsFromModuleToAccount(ctx context.Context, module string, to sdk.AccAddress, amt sdk.Coins) error {
	return b.SendCoins(ctx, authtypes.NewModuleAddress(module), to, amt)
}

// Prices are simulated reference prices. A pair with an error answers with it.
type Prices struct {
	Quotes map[string]expected.ReferencePrice
	Errors map[string]error
}

var _ expected.ReferencePrices = (*Prices)(nil)

func NewPrices() *Prices {
	return &Prices{Quotes: map[string]expected.ReferencePrice{}, Errors: map[string]error{}}
}

// Set quotes base at mantissa / 10^scale, observed now.
func (p *Prices) Set(ctx sdk.Context, base, quote string, mantissa int64, scale uint32) {
	p.Quotes[base+" "+quote] = expected.ReferencePrice{Mantissa: sdkmath.NewInt(mantissa), Scale: scale, ObservedUnixTime: ctx.BlockTime().Unix()}
}

func (p *Prices) ReferencePrice(_ sdk.Context, base, quote string) (expected.ReferencePrice, error) {
	if err := p.Errors[base+" "+quote]; err != nil {
		return expected.ReferencePrice{}, err
	}
	q, ok := p.Quotes[base+" "+quote]
	if !ok {
		return q, pledgeway.ErrNotFound.Wrapf("price of %s in %s", base, quote)
	}
	return q, nil
}

// Policy is a simulated x/policy that allows everything unless told otherwise.
type Policy struct {
	expected.Policy
	Owners map[string]string
	// Refuse answers for a scope.
	Refuse map[string]error
	Asked  []policytypes.Action
}

func NewPolicy(owners map[string]string) *Policy {
	return &Policy{Owners: owners, Refuse: map[string]error{}}
}

func (p *Policy) NamespaceOwner(_ sdk.Context, namespace string) (sdk.AccAddress, error) {
	if o, ok := p.Owners[namespace]; ok {
		return Addr(o), nil
	}
	return nil, pledgeway.ErrNotFound.Wrap(namespace)
}

func (p *Policy) ClaimScope(sdk.Context, string, sdk.AccAddress) error { return nil }

func (p *Policy) Evaluate(_ sdk.Context, a policytypes.Action) (policytypes.Decision, error) {
	if err := a.Validate(); err != nil {
		return policytypes.Decision{}, err
	}
	p.Asked = append(p.Asked, a)
	d := policytypes.Decision{Outcome: policytypes.Outcome_OUTCOME_ALLOW}
	for _, scope := range policytypes.Scopes(a.Scope) {
		if err := p.Refuse[scope]; errors.Is(err, pledgeway.ErrHeld) {
			d.Outcome = policytypes.Outcome_OUTCOME_HOLD
		} else if err != nil {
			d.Outcome = policytypes.Outcome_OUTCOME_DENY
		}
	}
	return d, nil
}

func (p *Policy) Authorize(ctx sdk.Context, a policytypes.Action) (policytypes.Decision, error) {
	if err := policytypes.ValidateOperation(a.Operation); err != nil {
		return policytypes.Decision{}, err
	}
	d, err := p.Evaluate(ctx, a)
	if err != nil {
		return d, err
	}
	return d, d.Err()
}

// Events counts the events of one name in a context.
func Events(t *testing.T, ctx sdk.Context, name string) (n int) {
	t.Helper()
	for _, e := range ctx.EventManager().Events() {
		if e.Type == name {
			n++
		}
	}
	return n
}
