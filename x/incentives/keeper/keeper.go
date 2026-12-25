// Package keeper pays rewards to stakers out of budgets that were funded
// before. The rewards stream block by block in proportion to stake, so a
// stake earns for the blocks it was there and for no others.
package keeper

import (
	"errors"

	"cosmossdk.io/collections"
	corestore "cosmossdk.io/core/store"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/codec"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/incentives/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

type (
	pairKey     = collections.Pair[string, string]
	gaugeKey    = collections.Pair[string, uint64]
	positionKey = collections.Triple[string, uint64, string]
	receiptKey  = collections.Triple[string, uint64, string]
)

// Keeper owns the programs, stakes and budgets.
type Keeper struct {
	authority string
	bank      expected.Bank
	pool      expected.CommunityPool
	policy    expected.Policy
	custody   expected.LiquidityCustody
	scores    expected.Scores

	Schema     collections.Schema
	Params     collections.Item[types.Params]
	Programs   collections.Map[string, types.Program]
	Gauges     collections.Map[gaugeKey, types.Gauge]
	Positions  collections.Map[positionKey, types.Position]
	Budgets    collections.Map[pairKey, types.Budget]
	Fundings   collections.Map[pairKey, types.Funding]
	Receipts   collections.Map[receiptKey, types.EpochReceipt]
	Operations pledgeway.Operations
}

var _ expected.IncentiveFunder = (*Keeper)(nil)

// NewKeeper wires the keeper. custody names the accounts that may not stake.
func NewKeeper(cdc codec.BinaryCodec, store corestore.KVStoreService, bank expected.Bank, pool expected.CommunityPool,
	policy expected.Policy, custody expected.LiquidityCustody, scores expected.Scores, authority string,
) *Keeper {
	sb := collections.NewSchemaBuilder(store)
	pairs := collections.PairKeyCodec(collections.StringKey, collections.StringKey)
	numbers := collections.PairKeyCodec(collections.StringKey, collections.Uint64Key)
	triples := collections.TripleKeyCodec(collections.StringKey, collections.Uint64Key, collections.StringKey)
	k := &Keeper{
		authority: authority, bank: bank, pool: pool, policy: policy, custody: custody, scores: scores,
		Params:     collections.NewItem(sb, types.ParamsKey, "params", codec.CollValue[types.Params](cdc)),
		Programs:   collections.NewMap(sb, types.ProgramsKey, "programs", collections.StringKey, codec.CollValue[types.Program](cdc)),
		Gauges:     collections.NewMap(sb, types.GaugesKey, "gauges", numbers, codec.CollValue[types.Gauge](cdc)),
		Positions:  collections.NewMap(sb, types.PositionsKey, "positions", triples, codec.CollValue[types.Position](cdc)),
		Budgets:    collections.NewMap(sb, types.BudgetsKey, "budgets", pairs, codec.CollValue[types.Budget](cdc)),
		Fundings:   collections.NewMap(sb, types.FundingsKey, "fundings", pairs, codec.CollValue[types.Funding](cdc)),
		Receipts:   collections.NewMap(sb, types.ReceiptsKey, "receipts", triples, codec.CollValue[types.EpochReceipt](cdc)),
		Operations: pledgeway.NewOperations(sb, types.OperationsKey, cdc),
	}
	schema, err := sb.Build()
	if err != nil {
		panic(err)
	}
	k.Schema = schema
	return k
}

func notFound(err error, kind string, id any) error {
	if errors.Is(err, collections.ErrNotFound) {
		return errorsmod.Wrapf(pledgeway.ErrNotFound, "%s %v", kind, id)
	}
	return err
}

// GetProgram returns a program as stored, or pledgeway.ErrNotFound.
func (k *Keeper) GetProgram(ctx sdk.Context, id string) (types.Program, error) {
	p, err := k.Programs.Get(ctx, id)
	return p, notFound(err, "incentive program", id)
}

func (k *Keeper) gauge(ctx sdk.Context, program string, id uint64) (types.Gauge, error) {
	g, err := k.Gauges.Get(ctx, collections.Join(program, id))
	return g, notFound(err, "gauge", id)
}

func (k *Keeper) setGauge(ctx sdk.Context, g types.Gauge) error {
	return k.Gauges.Set(ctx, collections.Join(g.Program, g.Id), g)
}

func (k *Keeper) gauges(ctx sdk.Context, program string) ([]types.Gauge, error) {
	it, err := k.Gauges.Iterate(ctx, collections.NewPrefixedPairRange[string, uint64](program))
	if err != nil {
		return nil, err
	}
	return it.Values()
}

// budget changes a budget and checks that its parts still make up its total.
func (k *Keeper) budget(ctx sdk.Context, program, denom string, change func(*types.Budget)) (types.Budget, error) {
	key := collections.Join(program, denom)
	b, err := k.Budgets.Get(ctx, key)
	if errors.Is(err, collections.ErrNotFound) {
		b, err = types.NewBudget(program, denom), nil
	}
	if err != nil {
		return b, err
	}
	change(&b)
	for _, part := range []sdkmath.Int{b.Free, b.Streaming, b.Owed, b.Dust} {
		if part.IsNegative() {
			return b, errorsmod.Wrapf(pledgeway.ErrInsufficient, "the %s budget of %s", denom, program)
		}
	}
	if err := b.Check(); err != nil {
		return b, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}
	return b, k.Budgets.Set(ctx, key, b)
}

// moving marks the context of a transfer.
type moving struct{}

// atomic runs do in a cached context and keeps its writes and events only
// when it succeeds. A send hook that calls back in the middle is refused.
func atomic(ctx sdk.Context, do func(sdk.Context) error) error {
	if ctx.Value(moving{}) != nil {
		return errorsmod.Wrap(pledgeway.ErrState, "a send hook cannot use the incentive programs")
	}
	cached, write := ctx.WithValue(moving{}, true).CacheContext()
	if err := do(cached); err != nil {
		return err
	}
	write()
	return nil
}

// response is a generated response message.
type response interface {
	pledgeway.Marshaler
	Unmarshal([]byte) error
}

// once runs an operation the first time its signer sends it, all or nothing.
func (k *Keeper) once(ctx sdk.Context, signer, operation string, msg pledgeway.Marshaler, res response, do func(sdk.Context) error) error {
	return atomic(ctx, func(ctx sdk.Context) error {
		return k.Operations.Once(ctx, signer, operation, msg, res, func() error { return do(ctx) })
	})
}

// receive runs a transfer into the module and checks that exactly the amount
// arrived.
func (k *Keeper) receive(ctx sdk.Context, amount sdk.Coins, send func() error) error {
	if err := k.bank.IsSendEnabledCoins(ctx, amount...); err != nil {
		return err
	}
	return k.measured(ctx, types.Address(), amount, send)
}

// pay sends out of the module. The ledger was lowered before, because a send
// hook can run code.
func (k *Keeper) pay(ctx sdk.Context, to sdk.AccAddress, amount sdk.Coins) error {
	if err := k.bank.IsSendEnabledCoins(ctx, amount...); err != nil {
		return err
	}
	if k.bank.BlockedAddr(to) {
		return errorsmod.Wrapf(sdkerrors.ErrUnauthorized, "%s is not allowed to receive funds", to)
	}
	return k.measured(ctx, to, amount, func() error {
		return k.bank.SendCoinsFromModuleToAccount(ctx, types.ModuleName, to, amount)
	})
}

func (k *Keeper) measured(ctx sdk.Context, to sdk.AccAddress, amount sdk.Coins, send func() error) error {
	before := make([]sdkmath.Int, len(amount))
	for i, c := range amount {
		before[i] = k.bank.GetBalance(ctx, to, c.Denom).Amount
	}
	if err := send(); err != nil {
		return err
	}
	for i, c := range amount {
		// A send restriction can redirect a transfer without an error.
		if arrived := k.bank.GetBalance(ctx, to, c.Denom).Amount.Sub(before[i]); !arrived.Equal(c.Amount) {
			return errorsmod.Wrapf(sdkerrors.ErrLogic, "%s arrived instead of %s", arrived, c)
		}
	}
	return nil
}

func emit(ctx sdk.Context, event, object string, attrs ...string) {
	e := sdk.NewEvent(event,
		sdk.NewAttribute("module_version", types.ModuleVersion),
		sdk.NewAttribute("object_id", object))
	for i := 0; i+1 < len(attrs); i += 2 {
		e = e.AppendAttributes(sdk.NewAttribute(attrs[i], attrs[i+1]))
	}
	ctx.EventManager().EmitEvent(e)
}
