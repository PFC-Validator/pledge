// Package keeper matches signed orders and settles them. An order, a quote and
// an acceptance are x/intents intents whose funds are reserved in x/collateral.
// A settlement takes the coins of all sides to the clearing account, pays them
// out from there and leaves nothing on it, all in one step or not at all. Only a
// closed set of orders pays in advance, see SearchPrice, and the clearing account
// holds its coins until the set is over.
package keeper

import (
	"errors"
	"strconv"

	"cosmossdk.io/collections"
	corestore "cosmossdk.io/core/store"
	errorsmod "cosmossdk.io/errors"
	"github.com/cosmos/cosmos-sdk/codec"
	sdk "github.com/cosmos/cosmos-sdk/types"

	collateral "github.com/terra-money/core/v2/x/collateral/types"
	"github.com/terra-money/core/v2/x/marketexecution/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

type (
	pairKey = collections.Pair[string, string]
	// batchKey is a market and a batch number.
	batchKey = collections.Pair[string, uint64]
	// fillKey is a market, a batch number and an order ID.
	fillKey = collections.Triple[string, uint64, string]
	// orderFillKey is an order ID and a batch number.
	orderFillKey = collections.Pair[string, uint64]
	// bookKey is a market, a side, a rank by price and a sequence.
	bookKey = collections.Quad[string, int32, uint64, uint64]
)

// Keeper owns the markets, their books and the receipts.
type Keeper struct {
	authority string
	bank      expected.Bank
	funds     expected.OrderFunds
	intents   expected.OrderIntents
	policy    expected.Policy
	fees      expected.TradeFees

	Schema  collections.Schema
	Params  collections.Item[types.Params]
	Markets collections.Map[string, types.Market]
	Orders  collections.Map[string, types.Order]
	// OrdersByAccount lists every order of a principal.
	OrdersByAccount collections.KeySet[pairKey]
	// Book holds the open orders in priority order.
	Book    collections.Map[bookKey, string]
	Batches collections.Map[batchKey, types.Batch]
	Fills   collections.Map[fillKey, types.Fill]
	// FillsByOrder points an order to its fills.
	FillsByOrder collections.KeySet[orderFillKey]
	// Trades are keyed by the acceptance.
	Trades collections.Map[string, types.Trade]
	// CancelMarks are keyed by principal and order ID.
	CancelMarks collections.Map[pairKey, types.CancelMark]
	// Uses maps a reservation to the open intent it backs.
	Uses collections.Map[string, string]
}

// NewKeeper wires the keeper. Its handlers are registered with x/intents and
// x/topics, and the keeper itself with x/collateral as the guard of its
// reservations.
func NewKeeper(
	cdc codec.BinaryCodec, store corestore.KVStoreService, bank expected.Bank, funds expected.OrderFunds,
	intents expected.OrderIntents, policy expected.Policy, fees expected.TradeFees, authority string,
) *Keeper {
	sb := collections.NewSchemaBuilder(store)
	pair := collections.PairKeyCodec(collections.StringKey, collections.StringKey)
	numbered := collections.PairKeyCodec(collections.StringKey, collections.Uint64Key)
	k := &Keeper{
		authority: authority, bank: bank, funds: funds, intents: intents, policy: policy, fees: fees,
		Params:          collections.NewItem(sb, types.ParamsKey, "params", codec.CollValue[types.Params](cdc)),
		Markets:         collections.NewMap(sb, types.MarketsKey, "markets", collections.StringKey, codec.CollValue[types.Market](cdc)),
		Orders:          collections.NewMap(sb, types.OrdersKey, "orders", collections.StringKey, codec.CollValue[types.Order](cdc)),
		OrdersByAccount: collections.NewKeySet(sb, types.OrdersByAccountKey, "orders_by_account", pair),
		Book: collections.NewMap(sb, types.BookKey, "book",
			collections.QuadKeyCodec(collections.StringKey, collections.Int32Key, collections.Uint64Key, collections.Uint64Key), collections.StringValue),
		Batches: collections.NewMap(sb, types.BatchesKey, "batches", numbered, codec.CollValue[types.Batch](cdc)),
		Fills: collections.NewMap(sb, types.FillsKey, "fills",
			collections.TripleKeyCodec(collections.StringKey, collections.Uint64Key, collections.StringKey), codec.CollValue[types.Fill](cdc)),
		FillsByOrder: collections.NewKeySet(sb, types.FillsByOrderKey, "fills_by_order", numbered),
		Trades:       collections.NewMap(sb, types.TradesKey, "trades", collections.StringKey, codec.CollValue[types.Trade](cdc)),
		CancelMarks:  collections.NewMap(sb, types.CancelMarksKey, "cancel_marks", pair, codec.CollValue[types.CancelMark](cdc)),
		Uses:         collections.NewMap(sb, types.UsesKey, "uses", collections.StringKey, collections.StringValue),
	}
	schema, err := sb.Build()
	if err != nil {
		panic(err)
	}
	k.Schema = schema
	return k
}

func notFound(err error, format string, args ...any) error {
	if errors.Is(err, collections.ErrNotFound) {
		return errorsmod.Wrapf(pledgeway.ErrNotFound, format, args...)
	}
	return err
}

func (k *Keeper) market(ctx sdk.Context, id string) (types.Market, error) {
	m, err := k.Markets.Get(ctx, id)
	return m, notFound(err, "market %.260q", id)
}

func (k *Keeper) order(ctx sdk.Context, id string) (types.Order, error) {
	o, err := k.Orders.Get(ctx, id)
	return o, notFound(err, "order %.80q", id)
}

// moving marks the context of a transfer.
type moving struct{}

func inTransfer(ctx sdk.Context) sdk.Context { return ctx.WithValue(moving{}, true) }

// refuseReentry stops a denom's send hook, which can be a contract, from
// changing the module's records in the middle of a settlement.
func refuseReentry(ctx sdk.Context) error {
	if ctx.Value(moving{}) != nil {
		return errorsmod.Wrap(pledgeway.ErrState, "a send hook cannot use the markets")
	}
	return nil
}

// atomic runs do in a cached context and keeps its writes and events only
// when it succeeds.
func atomic(ctx sdk.Context, do func(sdk.Context) error) error {
	if err := refuseReentry(ctx); err != nil {
		return err
	}
	cached, write := ctx.CacheContext()
	if err := do(cached); err != nil {
		return err
	}
	write()
	return nil
}

// CreateMarket opens an empty market. The same request again changes nothing.
func (k *Keeper) CreateMarket(ctx sdk.Context, msg *types.MsgCreateMarket) error {
	m := types.Market{
		Id: msg.Id, Owner: msg.Owner, BaseDenom: msg.BaseDenom, QuoteDenom: msg.QuoteDenom, Lot: msg.Lot, Tick: msg.Tick,
		MinLots: msg.MinLots, BatchBlocks: msg.BatchBlocks, CreatedHeight: ctx.BlockHeight(),
	}
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	if err := m.Validate(params); err != nil {
		return err
	}
	owner, err := k.policy.NamespaceOwner(ctx, pledgeway.Namespace(m.Id))
	if err != nil {
		return err
	}
	if owner.String() != m.Owner {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%s does not own the namespace of %s", m.Owner, m.Id)
	}
	old, err := k.Markets.Get(ctx, m.Id)
	if err == nil {
		if !old.SameTerms(m) {
			return errorsmod.Wrapf(pledgeway.ErrConflict, "market %s", m.Id)
		}
		return nil
	}
	if !errors.Is(err, collections.ErrNotFound) {
		return err
	}
	return atomic(ctx, func(ctx sdk.Context) error {
		// Otherwise someone else could write the market's first rules.
		if err := k.policy.ClaimScope(ctx, m.Id, owner); err != nil {
			return err
		}
		emit(ctx, types.EventMarketCreated, m.Id, attribute("owner", m.Owner), attribute("base", m.BaseDenom), attribute("quote", m.QuoteDenom))
		return k.Markets.Set(ctx, m.Id, m)
	})
}

// PauseMarket stops or resumes the market's batches.
func (k *Keeper) PauseMarket(ctx sdk.Context, msg *types.MsgPauseMarket) error {
	return atomic(ctx, func(ctx sdk.Context) error {
		m, err := k.market(ctx, msg.Market)
		if err != nil {
			return err
		}
		if m.Owner != msg.Owner {
			return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%.80q does not own market %s", msg.Owner, m.Id)
		}
		m.Paused = msg.Paused
		emit(ctx, types.EventMarketPaused, m.Id, attribute(types.AttributePaused, strconv.FormatBool(m.Paused)))
		return k.Markets.Set(ctx, m.Id, m)
	})
}

// SetMinLots changes the market's smallest order.
func (k *Keeper) SetMinLots(ctx sdk.Context, msg *types.MsgSetMinLots) error {
	return atomic(ctx, func(ctx sdk.Context) error {
		m, err := k.market(ctx, msg.Market)
		if err != nil {
			return err
		}
		if m.Owner != msg.Owner {
			return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%.80q does not own market %s", msg.Owner, m.Id)
		}
		m.MinLots = msg.MinLots
		if err := m.Validate(types.Ceilings()); err != nil {
			return err
		}
		emit(ctx, types.EventMinLotsSet, m.Id, attribute(types.AttributeLots, number(m.MinLots)))
		return k.Markets.Set(ctx, m.Id, m)
	})
}

// CanRelease refuses while an open intent rests on the reservation. Only the
// intent's principal can open one, and it can always cancel it.
func (k *Keeper) CanRelease(ctx sdk.Context, reservation collateral.Reservation) error {
	id, err := k.Uses.Get(ctx, reservation.Id)
	if errors.Is(err, collections.ErrNotFound) {
		return nil
	}
	if err == nil {
		err = errorsmod.Wrapf(pledgeway.ErrState, "reservation %s backs the open intent %s", reservation.Id, id)
	}
	return err
}

func attribute(key, value string) sdk.Attribute { return sdk.NewAttribute(key, value) }

func number(i uint64) string { return strconv.FormatUint(i, 10) }

func emit(ctx sdk.Context, event, object string, attributes ...sdk.Attribute) {
	ctx.EventManager().EmitEvent(sdk.NewEvent(event, append([]sdk.Attribute{
		attribute(types.AttributeModuleVersion, types.ModuleVersion),
		attribute(types.AttributeObjectID, object),
	}, attributes...)...))
}
