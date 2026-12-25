// Package keeper keeps the Alliance LP book: who provided which assets, on
// which venue and under which terms, and the custody that backs it. It decides
// nothing about where funds should go. That is x/liquidity's part.
package keeper

import (
	"errors"

	"cosmossdk.io/collections"
	corestore "cosmossdk.io/core/store"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/codec"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/alliancelp/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

type (
	pairKey   = collections.Pair[string, string]
	numberKey = collections.Pair[string, uint64]
	lotKey    = collections.Triple[string, string, uint64]
)

// Keeper owns the book.
type Keeper struct {
	authority  string
	bank       expected.Bank
	pool       expected.CommunityPool
	policy     expected.Policy
	risk       expected.OperationalRisk
	incentives expected.IncentiveFunder
	venues     map[string]expected.LiquidityVenue
	simulated  *simulatedVenue

	Schema    collections.Schema
	Params    collections.Item[types.Params]
	Venues    collections.Map[string, types.Venue]
	Accounts  collections.Map[string, types.Account]
	Terms     collections.Map[numberKey, types.Terms]
	Balances  collections.Map[pairKey, types.Balance]
	Fundings  collections.Map[pairKey, types.Funding]
	Positions collections.Map[pairKey, types.Position]
	// VenueShares adds up the shares of every position in a venue.
	VenueShares collections.Map[string, sdkmath.Int]
	Lots        collections.Map[lotKey, types.Lot]
	// OpenLots lists the lots that still have shares, so that a long history
	// costs an exit nothing.
	OpenLots   collections.KeySet[lotKey]
	Harvests   collections.Map[numberKey, types.Harvest]
	Operations pledgeway.Operations
	// Custodies names the account of each custody address.
	Custodies        collections.Map[string, string]
	SimulatedPools   collections.Map[string, types.SimulatedPool]
	SimulatedHolders collections.Map[pairKey, types.SimulatedHolder]
}

var (
	_ expected.LiquidityBook    = (*Keeper)(nil)
	_ expected.LiquidityCustody = (*Keeper)(nil)
)

// NewKeeper wires the keeper. Venue kinds need RegisterVenueKind.
func NewKeeper(cdc codec.BinaryCodec, store corestore.KVStoreService, bank expected.Bank, pool expected.CommunityPool,
	policy expected.Policy, risk expected.OperationalRisk, authority string,
) *Keeper {
	sb := collections.NewSchemaBuilder(store)
	pairs := collections.PairKeyCodec(collections.StringKey, collections.StringKey)
	numbers := collections.PairKeyCodec(collections.StringKey, collections.Uint64Key)
	lots := collections.TripleKeyCodec(collections.StringKey, collections.StringKey, collections.Uint64Key)
	k := &Keeper{
		authority: authority, bank: bank, pool: pool, policy: policy, risk: risk,
		venues:      make(map[string]expected.LiquidityVenue),
		Params:      collections.NewItem(sb, types.ParamsKey, "params", codec.CollValue[types.Params](cdc)),
		Venues:      collections.NewMap(sb, types.VenuesKey, "venues", collections.StringKey, codec.CollValue[types.Venue](cdc)),
		Accounts:    collections.NewMap(sb, types.AccountsKey, "accounts", collections.StringKey, codec.CollValue[types.Account](cdc)),
		Terms:       collections.NewMap(sb, types.TermsKey, "terms", numbers, codec.CollValue[types.Terms](cdc)),
		Balances:    collections.NewMap(sb, types.BalancesKey, "balances", pairs, codec.CollValue[types.Balance](cdc)),
		Fundings:    collections.NewMap(sb, types.FundingsKey, "fundings", pairs, codec.CollValue[types.Funding](cdc)),
		Positions:   collections.NewMap(sb, types.PositionsKey, "positions", pairs, codec.CollValue[types.Position](cdc)),
		VenueShares: collections.NewMap(sb, types.VenueSharesKey, "venue_shares", collections.StringKey, sdk.IntValue),
		Lots:        collections.NewMap(sb, types.LotsKey, "lots", lots, codec.CollValue[types.Lot](cdc)),
		OpenLots:    collections.NewKeySet(sb, types.OpenLotsKey, "open_lots", lots),
		Harvests:    collections.NewMap(sb, types.HarvestsKey, "harvests", numbers, codec.CollValue[types.Harvest](cdc)),
		Operations:  pledgeway.NewOperations(sb, types.OperationsKey, cdc),
		Custodies:   collections.NewMap(sb, types.CustodiesKey, "custodies", collections.StringKey, collections.StringValue),
		SimulatedPools: collections.NewMap(sb, types.SimulatedPoolsKey, "simulated_pools",
			collections.StringKey, codec.CollValue[types.SimulatedPool](cdc)),
		SimulatedHolders: collections.NewMap(sb, types.SimulatedHoldersKey, "simulated_holders",
			pairs, codec.CollValue[types.SimulatedHolder](cdc)),
	}
	schema, err := sb.Build()
	if err != nil {
		panic(err)
	}
	k.Schema = schema
	return k
}

// RegisterVenueKind adds an adapter. It panics when the kind has another one.
func (k *Keeper) RegisterVenueKind(kind string, v expected.LiquidityVenue) {
	if _, ok := k.venues[kind]; ok || v == nil {
		panic("alliancelp: venue kind " + kind + " has no adapter or two")
	}
	k.venues[kind] = v
}

// SetIncentives connects x/incentives. Without it the incentive leg of a
// harvest stays pending.
func (k *Keeper) SetIncentives(f expected.IncentiveFunder) { k.incentives = f }

// IsCustody reports whether an address holds an account's funds.
func (k *Keeper) IsCustody(ctx sdk.Context, address string) (bool, error) {
	return k.Custodies.Has(ctx, address)
}

// GetAccount returns an account, or pledgeway.ErrNotFound.
func (k *Keeper) GetAccount(ctx sdk.Context, id string) (types.Account, error) {
	a, err := k.Accounts.Get(ctx, id)
	return a, notFound(err, "liquidity account", id)
}

// GetVenue returns a venue, or pledgeway.ErrNotFound.
func (k *Keeper) GetVenue(ctx sdk.Context, id string) (types.Venue, error) {
	v, err := k.Venues.Get(ctx, id)
	return v, notFound(err, "venue", id)
}

// GetPosition returns a position, or pledgeway.ErrNotFound.
func (k *Keeper) GetPosition(ctx sdk.Context, account, venue string) (types.Position, error) {
	p, err := k.Positions.Get(ctx, collections.Join(account, venue))
	return p, notFound(err, "position", account+" in "+venue)
}

// setPosition writes a position and keeps the total of its venue.
func (k *Keeper) setPosition(ctx sdk.Context, p types.Position) error {
	key := collections.Join(p.Account, p.Venue)
	old, err := k.Positions.Get(ctx, key)
	if errors.Is(err, collections.ErrNotFound) {
		old.Shares, err = sdkmath.ZeroInt(), nil
	}
	if err != nil {
		return err
	}
	if !old.Shares.Equal(p.Shares) {
		total, err := k.ManagedShares(ctx, p.Venue)
		if err != nil {
			return err
		}
		if total = total.Add(p.Shares).Sub(old.Shares); total.IsZero() {
			err = k.VenueShares.Remove(ctx, p.Venue)
		} else {
			err = k.VenueShares.Set(ctx, p.Venue, total)
		}
		if err != nil {
			return err
		}
	}
	return k.Positions.Set(ctx, key, p)
}

// ManagedShares is how many shares of a venue the whole book has.
func (k *Keeper) ManagedShares(ctx sdk.Context, venue string) (sdkmath.Int, error) {
	total, err := k.VenueShares.Get(ctx, venue)
	if errors.Is(err, collections.ErrNotFound) {
		return sdkmath.ZeroInt(), nil
	}
	return total, err
}

// GetBalance returns what an account holds of a denom beside its positions.
func (k *Keeper) GetBalance(ctx sdk.Context, account, denom string) (types.Balance, error) {
	b, err := k.Balances.Get(ctx, collections.Join(account, denom))
	if errors.Is(err, collections.ErrNotFound) {
		return types.ZeroBalance(account, denom), nil
	}
	return b, err
}

// GetPool describes a venue's pool as it is now.
func (k *Keeper) GetPool(ctx sdk.Context, venue string) (types.Pool, error) {
	v, err := k.GetVenue(ctx, venue)
	if err != nil {
		return types.Pool{}, err
	}
	p, _, err := k.poolOf(ctx, v)
	return p, err
}

// poolOf asks the adapter, and refuses a pool that is no longer the one
// governance approved.
func (k *Keeper) poolOf(ctx sdk.Context, v types.Venue) (types.Pool, expected.LiquidityVenue, error) {
	adapter, ok := k.venues[v.Kind]
	if !ok {
		return types.Pool{}, nil, errorsmod.Wrapf(pledgeway.ErrNotAllowed, "venue kind %s is not enabled", v.Kind)
	}
	p, err := adapter.Pool(ctx, v.Pool)
	if err != nil {
		return p, nil, err
	}
	if p.Address.String() != v.Address || p.ShareDenom != v.ShareDenom || p.FeeMode != v.FeeMode || p.Simulated != v.Simulated ||
		p.Reserves[0].Denom != v.Denoms[0] || p.Reserves[1].Denom != v.Denoms[1] {
		return p, nil, errorsmod.Wrapf(pledgeway.ErrState, "the pool of venue %s is not the one that was approved", v.Id)
	}
	return p, adapter, nil
}

func notFound(err error, kind, id string) error {
	if errors.Is(err, collections.ErrNotFound) {
		return errorsmod.Wrapf(pledgeway.ErrNotFound, "%s %.160q", kind, id)
	}
	return err
}

func unauthorized(format string, args ...any) error {
	return errorsmod.Wrapf(pledgeway.ErrUnauthorized, format, args...)
}

// moving marks the context of a transfer.
type moving struct{}

// atomic runs do in a cached context and keeps its writes and events only
// when it succeeds.
//
// A denom's send hook can be a contract. A call that it makes into this module
// in the middle of another would see half a move, so it is refused.
func atomic(ctx sdk.Context, do func(sdk.Context) error) error {
	if ctx.Value(moving{}) != nil {
		return errorsmod.Wrap(pledgeway.ErrState, "a send hook cannot move treasury liquidity")
	}
	return nested(ctx.WithValue(moving{}, true), do)
}

// nested is atomic for a part of a move that is already marked.
func nested(ctx sdk.Context, do func(sdk.Context) error) error {
	cached, write := ctx.CacheContext()
	if err := do(cached); err != nil {
		return err
	}
	write()
	return nil
}

// claimGas is far more than a claim and the payments of its harvests need.
const claimGas = 2_000_000

// contained is nested with a gas limit of its own. A failure, a panic or a
// lack of gas stays inside. The caller pays for the gas and cannot choose a
// limit that makes only this part fail.
func contained(ctx sdk.Context, gas uint64, do func(sdk.Context) error) (err error) {
	meter := storetypes.NewGasMeter(gas)
	defer func() { ctx.GasMeter().ConsumeGas(meter.GasConsumedToLimit(), "liquidity fees") }()
	defer func() {
		switch r := recover().(type) {
		case nil:
		case storetypes.ErrorOutOfGas, storetypes.ErrorGasOverflow:
			err = errorsmod.Wrapf(pledgeway.ErrLimit, "more than %d gas", gas)
		default:
			ctx.Logger().Error("a venue panicked", "module", "x/"+types.ModuleName, "panic", r)
			err = errorsmod.Wrap(pledgeway.ErrState, "the venue panicked")
		}
	}()
	return nested(ctx.WithGasMeter(meter), do)
}

// change adds to an account's balance of a denom and refuses to go below zero.
func (k *Keeper) change(ctx sdk.Context, account, denom string, by func(*types.Balance)) error {
	b, err := k.GetBalance(ctx, account, denom)
	if err != nil {
		return err
	}
	by(&b)
	if b.Idle.IsNegative() || b.Pending.IsNegative() {
		return errorsmod.Wrapf(pledgeway.ErrInsufficient, "account %s does not have enough %s", account, denom)
	}
	return k.Balances.Set(ctx, collections.Join(account, denom), b)
}

func (k *Keeper) addIdle(ctx sdk.Context, account string, coins sdk.Coins) error {
	for _, c := range coins {
		if err := k.change(ctx, account, c.Denom, func(b *types.Balance) { b.Idle = b.Idle.Add(c.Amount) }); err != nil {
			return err
		}
	}
	return nil
}

// custody measures one account's coins and shares.
type custody struct {
	k       *Keeper
	address sdk.AccAddress
}

func custodyOf(k *Keeper, account string) custody { return custody{k, types.CustodyAddress(account)} }

func (c custody) coins(ctx sdk.Context, denoms ...string) []sdkmath.Int {
	out := make([]sdkmath.Int, len(denoms))
	for i, d := range denoms {
		out[i] = c.k.bank.GetBalance(ctx, c.address, d).Amount
	}
	return out
}

// moved runs do and returns how much of each denom came in. What went out is
// negative.
func (c custody) moved(ctx sdk.Context, denoms []string, do func() error) ([]sdkmath.Int, error) {
	before := c.coins(ctx, denoms...)
	if err := do(); err != nil {
		return nil, err
	}
	after := c.coins(ctx, denoms...)
	for i := range after {
		after[i] = after[i].Sub(before[i])
	}
	return after, nil
}

func mismatch(what string, got, want any) error {
	return errorsmod.Wrapf(sdkerrors.ErrLogic, "%s moved %s, not %s", what, got, want)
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
