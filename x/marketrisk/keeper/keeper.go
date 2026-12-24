// Package keeper implements isolated lending markets with one lender each.
// Interest and the sharing of a lender's funds belong to whoever the lender is.
package keeper

import (
	"errors"
	"slices"
	"strings"

	"cosmossdk.io/collections"
	corestore "cosmossdk.io/core/store"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/codec"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/marketrisk/types"
	operationalrisk "github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/exact"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	"github.com/terra-money/core/v2/x/pledgeway/market"
)

type (
	numberKey   = collections.Pair[string, uint64]
	positionKey = collections.Pair[string, string]
	dueKey      = collections.Pair[int64, string]
)

// Keeper owns the markets, their positions and their custody.
type Keeper struct {
	authority string
	policy    expected.Policy
	risk      expected.OperationalRisk
	prices    expected.ReferencePrices
	queue     expected.LiquidationQueue
	escrow    market.Escrow

	Schema  collections.Schema
	Params  collections.Item[types.Params]
	Markets collections.Map[string, types.Market]
	Configs collections.Map[numberKey, types.ConfigRecord]
	// Pending is each market's next config, if it has one.
	Pending      collections.Map[string, types.PendingConfig]
	Positions    collections.Map[positionKey, types.Position]
	Liquidations collections.Map[numberKey, types.Liquidation]
	Events       collections.Map[numberKey, types.MarketEvent]
	// OpenEvents is each market's event that has not happened, if it has one.
	OpenEvents collections.Map[string, uint64]
	// Due lists the markets that the start of a block has to look at, by time.
	Due        collections.KeySet[dueKey]
	Operations pledgeway.Operations
}

// NewKeeper wires the keeper. risk and queue are this module's own handles.
func NewKeeper(
	cdc codec.BinaryCodec, store corestore.KVStoreService, bank expected.Bank, policy expected.Policy,
	risk expected.OperationalRisk, prices expected.ReferencePrices, queue expected.LiquidationQueue, authority string,
) *Keeper {
	sb := collections.NewSchemaBuilder(store)
	str, numbered := collections.StringKey, collections.PairKeyCodec(collections.StringKey, collections.Uint64Key)
	k := &Keeper{
		authority: authority, policy: policy, risk: risk, prices: prices, queue: queue, escrow: market.NewEscrow(bank, types.ModuleName),
		Params:       collections.NewItem(sb, types.ParamsKey, "params", codec.CollValue[types.Params](cdc)),
		Markets:      collections.NewMap(sb, types.MarketsKey, "markets", str, codec.CollValue[types.Market](cdc)),
		Configs:      collections.NewMap(sb, types.ConfigsKey, "configs", numbered, codec.CollValue[types.ConfigRecord](cdc)),
		Pending:      collections.NewMap(sb, types.PendingKey, "pending", str, codec.CollValue[types.PendingConfig](cdc)),
		Positions:    collections.NewMap(sb, types.PositionsKey, "positions", collections.PairKeyCodec(str, str), codec.CollValue[types.Position](cdc)),
		Liquidations: collections.NewMap(sb, types.LiquidationsKey, "liquidations", numbered, codec.CollValue[types.Liquidation](cdc)),
		Events:       collections.NewMap(sb, types.EventsKey, "events", numbered, codec.CollValue[types.MarketEvent](cdc)),
		OpenEvents:   collections.NewMap(sb, types.OpenEventsKey, "open_events", str, collections.Uint64Value),
		Due:          collections.NewKeySet(sb, types.DueKey, "due", collections.PairKeyCodec(collections.Int64Key, str)),
		Operations:   pledgeway.NewOperations(sb, types.OperationsKey, cdc),
	}
	schema, err := sb.Build()
	if err != nil {
		panic(err)
	}
	k.Schema = schema
	return k
}

// GetMarket returns a market as it is stored, without what is due, or
// pledgeway.ErrNotFound.
func (k *Keeper) GetMarket(ctx sdk.Context, id string) (types.Market, error) {
	m, err := k.Markets.Get(ctx, id)
	return m, market.NotFound(err, "market", id)
}

// SubjectOwner makes a market's owner the owner of its scope.
func (k *Keeper) SubjectOwner(ctx sdk.Context, ref string) (sdk.AccAddress, error) {
	m, err := k.GetMarket(ctx, ref)
	if err != nil {
		return nil, err
	}
	return sdk.AccAddressFromBech32(m.Owner)
}

// position returns a borrower's account, which is empty before its first use.
func (k *Keeper) position(ctx sdk.Context, id, borrower string) (types.Position, error) {
	p, found, err := market.Lookup(ctx, k.Positions, collections.Join(id, borrower))
	if err == nil && !found {
		p = types.NewPosition(id, borrower)
	}
	return p, err
}

// save stores a market and one of its positions. A position with nothing in it
// is removed.
func (k *Keeper) save(ctx sdk.Context, m types.Market, p types.Position) error {
	if key := collections.Join(p.Market, p.Borrower); p.Empty() {
		if err := k.Positions.Remove(ctx, key); err != nil {
			return err
		}
	} else if err := k.Positions.Set(ctx, key, p); err != nil {
		return err
	}
	return k.Markets.Set(ctx, m.Id, m)
}

// impair replaces a position's expected loss.
func impair(m *types.Market, p *types.Position, amount sdkmath.Int) {
	m.Impaired, p.Impaired = m.Impaired.Sub(p.Impaired).Add(amount), amount
}

// pay sends coins out of a market's custody after its records were saved.
func (k *Keeper) pay(ctx sdk.Context, m types.Market, to string, amounts ...sdk.Coin) error {
	recipient, err := pledgeway.Address("recipient", to)
	if err != nil {
		return err
	}
	for _, a := range amounts {
		if err := k.escrow.Pay(ctx, m.Id, recipient, a); err != nil {
			return err
		}
	}
	return k.backed(ctx, m)
}

// backed checks both assets of a market against its custody.
func (k *Keeper) backed(ctx sdk.Context, m types.Market) error {
	if err := k.escrow.Backed(ctx, m.Id, m.Terms.CollateralDenom, m.CollateralOwed()); err != nil {
		return err
	}
	return k.escrow.Backed(ctx, m.Id, m.Terms.DebtDenom, m.DebtOwed())
}

func collateral(m types.Market, amount sdkmath.Int) sdk.Coin {
	return sdk.Coin{Denom: m.Terms.CollateralDenom, Amount: amount}
}

func debt(m types.Market, amount sdkmath.Int) sdk.Coin {
	return sdk.Coin{Denom: m.Terms.DebtDenom, Amount: amount}
}

// price returns the final price of a settled market and else a usable
// reference price.
func (k *Keeper) price(ctx sdk.Context, m types.Market) (types.Price, error) {
	if m.FinalPrice != nil {
		return *m.FinalPrice, nil
	}
	p, err := market.Price(ctx, k.prices, m.Terms.CollateralDenom, m.Terms.DebtDenom, m.Config.MaxPriceAgeSeconds, m.PriceAfterUnixTime)
	return types.Price{Mantissa: p.Mantissa, Scale: p.Scale, ObservedUnixTime: p.ObservedUnixTime}, err
}

func scope(id string) string { return operationalrisk.ScopeID(operationalrisk.TypeMarket, id) }

// operation makes a signer's operation ID unique on the chain.
func operation(signer, id string) string { return types.ModuleName + "/" + signer + "/" + id }

func request(m types.Market, action, operation string, amounts ...sdk.Coin) operationalrisk.Request {
	req := operationalrisk.Request{Scope: scope(m.Id), Action: action, Operation: operation}
	for _, a := range amounts {
		req.Amounts = append(req.Amounts, operationalrisk.Amount{Measure: a.Denom, Amount: a.Amount})
	}
	return req
}

// gate checks an action against the market's scope and charges its budgets.
// What adds risk needs a scope to exist.
func (k *Keeper) gate(ctx sdk.Context, m types.Market, action, operation string, addsRisk bool, amounts ...sdk.Coin) error {
	_, err := market.Consume(ctx, k.risk, addsRisk, request(m, action, operation, amounts...))
	return err
}

// gateSale lets the market's scope stop a liquidation by its state, but not
// because a budget is used up. The budget still records all of the sale, so that
// a trigger on it sees the large ones too.
func (k *Keeper) gateSale(ctx sdk.Context, m types.Market, operation string, sold sdk.Coin) error {
	err := market.Atomic(ctx, func(ctx sdk.Context) error {
		return k.gate(ctx, m, types.ActionLiquidate, operation, false, sold)
	})
	if !errors.Is(err, pledgeway.ErrHeld) || len(withoutBudgets(pledgeway.Reasons(err))) > 0 {
		return err
	}
	_, _, err = k.risk.Record(ctx, request(m, types.ActionLiquidate, operation, sold))
	return err
}

// withoutBudgets leaves out the reasons that are about capacity.
func withoutBudgets(reasons []string) []string {
	return slices.DeleteFunc(slices.Clone(reasons), func(r string) bool {
		code, _, _ := strings.Cut(r, ":")
		return code == operationalrisk.ReasonCapacity || code == operationalrisk.ReasonOperationLimit
	})
}

// active refuses what a market that is ending does not allow.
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

func emit(ctx sdk.Context, event, id string, attrs ...sdk.Attribute) {
	ctx.EventManager().EmitEvent(sdk.NewEvent(event,
		sdk.NewAttribute("module_version", types.ModuleVersion),
		sdk.NewAttribute("object_id", id),
	).AppendAttributes(attrs...))
}

func attr(key, value string) sdk.Attribute { return sdk.NewAttribute(key, value) }
