// Package keeper moves accounts of the Alliance LP book toward the target
// weights of a plan. It holds no funds. Every limit on a move is a budget in
// x/policy, which a tick can only use and never change.
package keeper

import (
	"errors"
	"strconv"

	"cosmossdk.io/collections"
	corestore "cosmossdk.io/core/store"
	errorsmod "cosmossdk.io/errors"
	"github.com/cosmos/cosmos-sdk/codec"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/liquidity/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

// Keeper owns the mandates.
type Keeper struct {
	authority string
	book      expected.LiquidityBook
	policy    expected.Policy
	prices    expected.PriceOracle
	scores    expected.Scores

	Schema   collections.Schema
	Params   collections.Item[types.Params]
	Mandates collections.Map[string, types.Mandate]
	Receipts collections.Map[collections.Pair[string, uint64], types.Receipt]
}

// NewKeeper wires the keeper.
func NewKeeper(cdc codec.BinaryCodec, store corestore.KVStoreService, book expected.LiquidityBook,
	policy expected.Policy, prices expected.PriceOracle, scores expected.Scores, authority string,
) *Keeper {
	sb := collections.NewSchemaBuilder(store)
	k := &Keeper{
		authority: authority, book: book, policy: policy, prices: prices, scores: scores,
		Params:   collections.NewItem(sb, types.ParamsKey, "params", codec.CollValue[types.Params](cdc)),
		Mandates: collections.NewMap(sb, types.MandatesKey, "mandates", collections.StringKey, codec.CollValue[types.Mandate](cdc)),
		Receipts: collections.NewMap(sb, types.ReceiptsKey, "receipts",
			collections.PairKeyCodec(collections.StringKey, collections.Uint64Key), codec.CollValue[types.Receipt](cdc)),
	}
	schema, err := sb.Build()
	if err != nil {
		panic(err)
	}
	k.Schema = schema
	return k
}

// GetMandate returns a mandate, or pledgeway.ErrNotFound.
func (k *Keeper) GetMandate(ctx sdk.Context, id string) (types.Mandate, error) {
	m, err := k.Mandates.Get(ctx, id)
	if errors.Is(err, collections.ErrNotFound) {
		return m, errorsmod.Wrapf(pledgeway.ErrNotFound, "mandate %.160q", id)
	}
	return m, err
}

func unauthorized(format string, args ...any) error {
	return errorsmod.Wrapf(pledgeway.ErrUnauthorized, format, args...)
}

func state(format string, args ...any) error {
	return errorsmod.Wrapf(pledgeway.ErrState, format, args...)
}

// atomic keeps the writes and events of do only when it succeeds.
func atomic(ctx sdk.Context, do func(sdk.Context) error) error {
	cached, write := ctx.CacheContext()
	if err := do(cached); err != nil {
		return err
	}
	write()
	return nil
}

// isolated is atomic with a gas limit, for calls that reach a venue. Whatever
// goes wrong there stays there, so that one pool cannot stop the others.
func isolated(ctx sdk.Context, gas uint64, do func(sdk.Context) error) (err error) {
	meter := storetypes.NewGasMeter(gas)
	defer func() { ctx.GasMeter().ConsumeGas(meter.GasConsumedToLimit(), "liquidity step") }()
	defer func() {
		switch r := recover().(type) {
		case nil:
		case storetypes.ErrorOutOfGas, storetypes.ErrorGasOverflow:
			err = errorsmod.Wrapf(pledgeway.ErrLimit, "the step used more than %d gas", gas)
		default:
			ctx.Logger().Error("liquidity step panicked", "panic", r)
			err = state("the step panicked")
		}
	}()
	return atomic(ctx.WithGasMeter(meter), do)
}

func number(n uint64) string { return strconv.FormatUint(n, 10) }

func emit(ctx sdk.Context, event, object string, attrs ...string) {
	e := sdk.NewEvent(event,
		sdk.NewAttribute("module_version", types.ModuleVersion),
		sdk.NewAttribute("object_id", object))
	for i := 0; i+1 < len(attrs); i += 2 {
		e = e.AppendAttributes(sdk.NewAttribute(attrs[i], attrs[i+1]))
	}
	ctx.EventManager().EmitEvent(e)
}
