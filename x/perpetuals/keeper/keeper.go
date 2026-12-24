// Package keeper clears isolated perpetual markets with one margin asset each.
//
// A market's custody holds three things: the margins, which are deposits and
// profits that were paid; the pool, which losers have paid in and winners have
// not received yet; and the insurance. A profit is a claim until the pool can
// pay it, so nobody's margin ever pays another one's profit. A loss beyond a
// margin is taken from the insurance. What that does not cover is recorded as
// the market's deficit and ends the market, and then every claim is paid the
// same part.
//
// The module decides margins and liquidations itself. x/marketrisk and
// x/liquidationqueue are for loans against a collateral that can be sold, and
// a position is neither.
package keeper

import (
	"errors"
	"slices"
	"strconv"
	"strings"

	"cosmossdk.io/collections"
	corestore "cosmossdk.io/core/store"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/codec"
	sdk "github.com/cosmos/cosmos-sdk/types"

	operationalrisk "github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/perpetuals/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/exact"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	"github.com/terra-money/core/v2/x/pledgeway/market"
)

type (
	pairKey   = collections.Pair[string, string]
	numberKey = collections.Pair[string, uint64]
	dueKey    = collections.Pair[int64, string]
)

// Keeper owns the markets, their positions and their custody.
type Keeper struct {
	authority string
	intents   expected.OrderIntents
	policy    expected.Policy
	risk      expected.OperationalRisk
	prices    expected.ReferencePrices
	fees      expected.TradeFees
	bank      expected.Bank
	escrow    market.Escrow

	Schema  collections.Schema
	Params  collections.Item[types.Params]
	Markets collections.Map[string, types.Market]
	Configs collections.Map[numberKey, types.ConfigRecord]
	// Pending is each market's next config, if it has one, and ConfigDue the
	// approved ones by height.
	Pending   collections.Map[string, types.PendingConfig]
	ConfigDue collections.KeySet[dueKey]
	Positions collections.Map[pairKey, types.Position]
	// Open lists the positions that have lots.
	Open         collections.KeySet[pairKey]
	Orders       collections.Map[string, types.Order]
	Fills        collections.Map[pairKey, types.Fill]
	Epochs       collections.Map[numberKey, types.FundingEpoch]
	Liquidations collections.Map[numberKey, types.Liquidation]
	// CancelMarks are keyed by trader and order ID.
	CancelMarks collections.Map[pairKey, types.CancelMark]
	// Due lists the markets that the start of a block has to look at, by time,
	// and DueTimes has each one's time.
	Due        collections.KeySet[dueKey]
	DueTimes   collections.Map[string, int64]
	Operations pledgeway.Operations
}

// NewKeeper wires the keeper. Its OrderHandler has to be registered with
// x/intents.
func NewKeeper(
	cdc codec.BinaryCodec, store corestore.KVStoreService, bank expected.Bank, intents expected.OrderIntents, policy expected.Policy,
	risk expected.OperationalRisk, prices expected.ReferencePrices, fees expected.TradeFees, authority string,
) *Keeper {
	sb := collections.NewSchemaBuilder(store)
	str := collections.StringKey
	pair, numbered := collections.PairKeyCodec(str, str), collections.PairKeyCodec(str, collections.Uint64Key)
	due := collections.PairKeyCodec(collections.Int64Key, str)
	k := &Keeper{
		authority: authority, intents: intents, policy: policy, risk: risk, prices: prices, fees: fees, bank: bank,
		escrow:       market.NewEscrow(bank, types.ModuleName),
		Params:       collections.NewItem(sb, types.ParamsKey, "params", codec.CollValue[types.Params](cdc)),
		Markets:      collections.NewMap(sb, types.MarketsKey, "markets", str, codec.CollValue[types.Market](cdc)),
		Configs:      collections.NewMap(sb, types.ConfigsKey, "configs", numbered, codec.CollValue[types.ConfigRecord](cdc)),
		Pending:      collections.NewMap(sb, types.PendingKey, "pending", str, codec.CollValue[types.PendingConfig](cdc)),
		ConfigDue:    collections.NewKeySet(sb, types.ConfigDueKey, "config_due", due),
		Positions:    collections.NewMap(sb, types.PositionsKey, "positions", pair, codec.CollValue[types.Position](cdc)),
		Open:         collections.NewKeySet(sb, types.OpenKey, "open", pair),
		Orders:       collections.NewMap(sb, types.OrdersKey, "orders", str, codec.CollValue[types.Order](cdc)),
		Fills:        collections.NewMap(sb, types.FillsKey, "fills", pair, codec.CollValue[types.Fill](cdc)),
		Epochs:       collections.NewMap(sb, types.EpochsKey, "epochs", numbered, codec.CollValue[types.FundingEpoch](cdc)),
		Liquidations: collections.NewMap(sb, types.LiquidationsKey, "liquidations", numbered, codec.CollValue[types.Liquidation](cdc)),
		CancelMarks:  collections.NewMap(sb, types.CancelMarksKey, "cancel_marks", pair, codec.CollValue[types.CancelMark](cdc)),
		Due:          collections.NewKeySet(sb, types.DueKey, "due", due),
		DueTimes:     collections.NewMap(sb, types.DueTimesKey, "due_times", str, collections.Int64Value),
		Operations:   pledgeway.NewOperations(sb, types.OperationsKey, cdc),
	}
	schema, err := sb.Build()
	if err != nil {
		panic(err)
	}
	k.Schema = schema
	return k
}

// transferring marks the context of a payment.
type transferring struct{}

func inTransfer(ctx sdk.Context) sdk.Context { return ctx.WithValue(transferring{}, true) }

// atomic runs do in a cached context and keeps its writes and events only when
// it succeeds. A denom's send hook can be a contract, and must not use the
// markets in the middle of a payment.
func atomic(ctx sdk.Context, do func(sdk.Context) error) error {
	if ctx.Value(transferring{}) != nil {
		return errorsmod.Wrap(pledgeway.ErrState, "a send hook cannot use the markets")
	}
	return market.Atomic(ctx, do)
}

// GetMarket returns a market as it is stored, without what is due, or
// pledgeway.ErrNotFound.
func (k *Keeper) GetMarket(ctx sdk.Context, id string) (types.Market, error) {
	m, err := k.Markets.Get(ctx, id)
	return m, market.NotFound(err, "market", id)
}

// SubjectOwner makes a market's owner the owner of its scope in
// x/operationalrisk.
func (k *Keeper) SubjectOwner(ctx sdk.Context, ref string) (sdk.AccAddress, error) {
	m, err := k.GetMarket(ctx, ref)
	if err != nil {
		return nil, err
	}
	return pledgeway.Address("owner", m.Owner)
}

// position returns a trader's account, which is empty before its first use.
func (k *Keeper) position(ctx sdk.Context, m types.Market, trader string) (types.Position, error) {
	p, found, err := market.Lookup(ctx, k.Positions, collections.Join(m.Id, trader))
	if err == nil && !found {
		p = types.NewPosition(m, trader)
	}
	return p, err
}

// save stores a market and some of its positions. A position with nothing in
// it is removed.
func (k *Keeper) save(ctx sdk.Context, m types.Market, positions ...types.Position) error {
	for _, p := range positions {
		key := collections.Join(p.Market, p.Trader)
		if p.Lots != 0 {
			if err := k.Open.Set(ctx, key); err != nil {
				return err
			}
		} else if err := k.Open.Remove(ctx, key); err != nil {
			return err
		}
		if p.Empty() {
			if err := k.Positions.Remove(ctx, key); err != nil {
				return err
			}
		} else if err := k.Positions.Set(ctx, key, p); err != nil {
			return err
		}
	}
	if err := k.Markets.Set(ctx, m.Id, m); err != nil {
		return err
	}
	return k.schedule(ctx, m)
}

// schedule records when a block has to look at a market again.
func (k *Keeper) schedule(ctx sdk.Context, m types.Market) error {
	now, at := ctx.BlockTime().Unix(), int64(0)
	switch m.Lifecycle {
	case types.Lifecycle_LIFECYCLE_ACTIVE:
		at = max(now+1, m.EpochUnixTime+m.Config.FundingPeriodSeconds)
	case types.Lifecycle_LIFECYCLE_SETTLEMENT_ONLY:
		if now < m.PriceDeadline() {
			at = now + 1
		}
	case types.Lifecycle_LIFECYCLE_FINALIZING:
		at = now + 1
	}
	old, found, err := market.Lookup(ctx, k.DueTimes, m.Id)
	if err != nil || found && old == at || !found && at == 0 {
		return err
	}
	if found {
		if err := k.Due.Remove(ctx, collections.Join(old, m.Id)); err != nil {
			return err
		}
	}
	if at == 0 {
		return k.DueTimes.Remove(ctx, m.Id)
	}
	if err := k.DueTimes.Set(ctx, m.Id, at); err != nil {
		return err
	}
	return k.Due.Set(ctx, collections.Join(at, m.Id))
}

func quote(m types.Market, amount sdkmath.Int) sdk.Coin {
	return sdk.Coin{Denom: m.Terms.QuoteDenom, Amount: amount}
}

// receive takes coins from an account after the records were saved.
func (k *Keeper) receive(ctx sdk.Context, m types.Market, from string, amount sdkmath.Int) error {
	payer, err := pledgeway.Address("payer", from)
	if err != nil {
		return err
	}
	return k.escrow.Receive(inTransfer(ctx), m.Id, payer, quote(m, amount))
}

// pay sends coins out of a market's custody after its records were saved.
func (k *Keeper) pay(ctx sdk.Context, m types.Market, to string, amount sdkmath.Int) error {
	recipient, err := pledgeway.Address("recipient", to)
	if err != nil {
		return err
	}
	if err := k.escrow.Pay(inTransfer(ctx), m.Id, recipient, quote(m, amount)); err != nil {
		return err
	}
	return k.backed(ctx, m)
}

func (k *Keeper) backed(ctx sdk.Context, m types.Market) error {
	return k.escrow.Backed(ctx, m.Id, m.Terms.QuoteDenom, m.Owed())
}

// prices are what a market measures with now.
type prices struct {
	index, mark uint64
	reliable    bool
	observed    int64
}

// price reads the index and works out the mark. Without a usable index it
// returns pledgeway.ErrHeld with the reason, and there is no other price that
// a caller could use instead. That holds for every failure of the source, so
// that none of them can stand in the way of a deposit or a cancellation. Once a
// market ended, only what was observed after that counts.
func (k *Keeper) price(ctx sdk.Context, m types.Market) (prices, error) {
	t, notBefore := m.Terms, int64(0)
	if m.EndedUnixTime > 0 {
		notBefore = m.EndedUnixTime + 1
	}
	p, err := market.Price(ctx, k.prices, t.IndexDenom, t.QuoteDenom, m.Config.MaxPriceAgeSeconds, notBefore)
	if err != nil && !errors.Is(err, pledgeway.ErrHeld) {
		err = pledgeway.WithReasons(errorsmod.Wrapf(pledgeway.ErrHeld, "%s: %v", market.ReasonPriceInvalid, err), market.ReasonPriceInvalid)
	}
	if err != nil {
		return prices{}, err
	}
	index, ok := t.Index(p.Mantissa, p.Scale)
	if !ok {
		return prices{}, pledgeway.WithReasons(errorsmod.Wrapf(pledgeway.ErrHeld, "%s: the index of market %s is less than a tick or too large", market.ReasonPriceInvalid, m.Id), market.ReasonPriceInvalid)
	}
	mark, reliable := m.Mark(index)
	return prices{index: index, mark: mark, reliable: reliable, observed: p.ObservedUnixTime}, nil
}

func scope(id string) string { return operationalrisk.ScopeID(operationalrisk.TypeMarket, id) }

// operation names an effect uniquely on the chain.
func operation(parts ...string) string {
	id := types.ModuleName
	for _, p := range parts {
		id += "/" + p
	}
	return id
}

// gate checks an action against the market's scope and charges its budgets.
// What adds risk needs a scope to exist.
func (k *Keeper) gate(ctx sdk.Context, m types.Market, action, op string, addsRisk bool, amount sdkmath.Int) error {
	_, err := market.Consume(ctx, k.risk, addsRisk, operationalrisk.Request{
		Scope: scope(m.Id), Action: action, Operation: op, Amounts: []operationalrisk.Amount{{Measure: m.Terms.QuoteDenom, Amount: amount}},
	})
	return err
}

// overBudget tells whether budgets are all that refuses an action.
func overBudget(reasons []string) bool {
	return len(reasons) > 0 && !slices.ContainsFunc(reasons, func(r string) bool { return !budgetReason(r) })
}

// budgetReason takes a reason with or without the budget's name behind it.
func budgetReason(reason string) bool {
	code, _, _ := strings.Cut(reason, ":")
	return code == operationalrisk.ReasonCapacity || code == operationalrisk.ReasonOperationLimit
}

// active refuses what only a trading market allows.
func active(m types.Market) error {
	if m.Lifecycle != types.Lifecycle_LIFECYCLE_ACTIVE {
		return pledgeway.WithReasons(errorsmod.Wrapf(pledgeway.ErrState, "market %s is in %s", m.Id, m.Lifecycle), types.ReasonLifecycle)
	}
	return nil
}

func positive(name string, amount sdkmath.Int) error {
	if !exact.Positive(amount) {
		return errorsmod.Wrapf(pledgeway.ErrLimit, "%s must be positive and at most 2^128", name)
	}
	return nil
}

// room refuses a sum that later products could not hold.
func room(name string, sum sdkmath.Int) error {
	if sum.GT(exact.MaxAmount()) {
		return errorsmod.Wrapf(pledgeway.ErrLimit, "%s would exceed 2^128", name)
	}
	return nil
}

func number(n uint64) string { return strconv.FormatUint(n, 10) }

func emit(ctx sdk.Context, event, id string, attrs ...sdk.Attribute) {
	ctx.EventManager().EmitEvent(sdk.NewEvent(event,
		sdk.NewAttribute("module_version", types.ModuleVersion),
		sdk.NewAttribute("object_id", id),
	).AppendAttributes(attrs...))
}

func attr(key, value string) sdk.Attribute { return sdk.NewAttribute(key, value) }
