// Package keeper implements the route ledger: requests that are sent at most
// once over a real ICS-20 packet, the evidence that moves each leg, and the
// books of the intermediate accounts the money passes through.
package keeper

import (
	"context"
	"errors"

	"cosmossdk.io/collections"
	corestore "cosmossdk.io/core/store"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/codec"
	sdk "github.com/cosmos/cosmos-sdk/types"
	transfertypes "github.com/cosmos/ibc-go/v11/modules/apps/transfer/types"
	channeltypes "github.com/cosmos/ibc-go/v11/modules/core/04-channel/types"
	ibcexported "github.com/cosmos/ibc-go/v11/modules/core/exported"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	"github.com/terra-money/core/v2/x/routes/types"
)

type (
	pairKey   = collections.Pair[string, string]
	entryKey  = collections.Triple[string, string, uint64]
	numberKey = collections.Pair[string, uint64]
)

// Transfer is the part of the ICS-20 transfer keeper the module uses.
type Transfer interface {
	Transfer(ctx context.Context, msg *transfertypes.MsgTransfer) (*transfertypes.MsgTransferResponse, error)
	TokenFromCoin(ctx sdk.Context, coin sdk.Coin) (transfertypes.Token, error)
}

// Channels is the part of the IBC channel keeper the module uses.
type Channels interface {
	GetChannel(ctx sdk.Context, port, channel string) (channeltypes.Channel, bool)
	GetChannelClientState(ctx sdk.Context, port, channel string) (string, ibcexported.ClientState, error)
	HasPacketCommitment(ctx sdk.Context, port, channel string, sequence uint64) bool
}

// Keeper owns the routes, their requests and the intermediate accounts.
type Keeper struct {
	authority string
	bank      expected.Bank
	policy    expected.Policy
	risk      expected.OperationalRisk
	transfer  Transfer
	channels  Channels
	adapters  map[string]CCTP
	principal func(sdk.Context, sdk.AccAddress) error

	Schema       collections.Schema
	Params       collections.Item[types.Params]
	Accounts     collections.Map[string, types.Account]
	Ledgers      collections.Map[pairKey, types.Ledger]    // by account and denom
	Movements    collections.Map[entryKey, types.Movement] // by account, denom and sequence
	Samples      collections.Map[entryKey, types.Sample]   // by account, denom and height
	Incidents    collections.Map[uint64, types.Incident]
	NextIncident collections.Sequence
	Routes       collections.Map[string, types.Route]
	Versions     collections.Map[numberKey, types.RouteVersion]
	// AccountRoutes lists the routes that ever drew on an account.
	AccountRoutes collections.KeySet[pairKey]
	Requests      collections.Map[string, types.Request]
	RouteRequests collections.KeySet[pairKey]
	Legs          collections.Map[numberKey, types.Leg]
	// Packets finds the request a packet belongs to, by channel and sequence.
	Packets  collections.Map[numberKey, string]
	Receipts collections.Map[string, types.Receipt]
	// Evidence holds what was used, for ever, and the request that used it.
	Evidence       collections.Map[string, string]
	SimulatedMints collections.Map[string, types.Mint]
	Operations     pledgeway.Operations
	// Checked is the last ledger that EndBlocker compared.
	Checked collections.Item[types.LedgerKey]
	// RiskOpen counts, for each x/operationalrisk scope, the packets that hold
	// its capacity.
	RiskOpen collections.Map[string, uint64]
	// Unconfirmed is the total of the mints that arrived and have no movement
	// yet, by recipient and denom. ConfirmMint or BookMint makes the movement.
	Unconfirmed collections.Map[pairKey, sdkmath.Int]
	// Commitments finds the request that a CCTP message was made for.
	Commitments collections.Map[[]byte, string]
}

// NewKeeper wires the keeper. No CCTP adapter is enabled.
func NewKeeper(cdc codec.BinaryCodec, store corestore.KVStoreService, bank expected.Bank, policy expected.Policy, risk expected.OperationalRisk, transfer Transfer, channels Channels, authority string) *Keeper {
	sb := collections.NewSchemaBuilder(store)
	pairs := collections.PairKeyCodec(collections.StringKey, collections.StringKey)
	numbers := collections.PairKeyCodec(collections.StringKey, collections.Uint64Key)
	entries := collections.TripleKeyCodec(collections.StringKey, collections.StringKey, collections.Uint64Key)
	k := &Keeper{
		authority: authority, bank: bank, policy: policy, risk: risk, transfer: transfer, channels: channels,
		adapters:  map[string]CCTP{},
		principal: func(sdk.Context, sdk.AccAddress) error { return nil },

		Params:         collections.NewItem(sb, types.ParamsKey, "params", codec.CollValue[types.Params](cdc)),
		Accounts:       collections.NewMap(sb, types.AccountsKey, "accounts", collections.StringKey, codec.CollValue[types.Account](cdc)),
		Ledgers:        collections.NewMap(sb, types.LedgersKey, "ledgers", pairs, codec.CollValue[types.Ledger](cdc)),
		Movements:      collections.NewMap(sb, types.MovementsKey, "movements", entries, codec.CollValue[types.Movement](cdc)),
		Samples:        collections.NewMap(sb, types.SamplesKey, "samples", entries, codec.CollValue[types.Sample](cdc)),
		Incidents:      collections.NewMap(sb, types.IncidentsKey, "incidents", collections.Uint64Key, codec.CollValue[types.Incident](cdc)),
		NextIncident:   collections.NewSequence(sb, types.NextIncidentKey, "next_incident"),
		Routes:         collections.NewMap(sb, types.RoutesKey, "routes", collections.StringKey, codec.CollValue[types.Route](cdc)),
		Versions:       collections.NewMap(sb, types.VersionsKey, "versions", numbers, codec.CollValue[types.RouteVersion](cdc)),
		AccountRoutes:  collections.NewKeySet(sb, types.AccountRoutesKey, "account_routes", pairs),
		Requests:       collections.NewMap(sb, types.RequestsKey, "requests", collections.StringKey, codec.CollValue[types.Request](cdc)),
		RouteRequests:  collections.NewKeySet(sb, types.RouteRequestsKey, "route_requests", pairs),
		Legs:           collections.NewMap(sb, types.LegsKey, "legs", numbers, codec.CollValue[types.Leg](cdc)),
		Packets:        collections.NewMap(sb, types.PacketsKey, "packets", numbers, collections.StringValue),
		Receipts:       collections.NewMap(sb, types.ReceiptsKey, "receipts", collections.StringKey, codec.CollValue[types.Receipt](cdc)),
		Evidence:       collections.NewMap(sb, types.EvidenceKey, "evidence", collections.StringKey, collections.StringValue),
		SimulatedMints: collections.NewMap(sb, types.SimulatedMintsKey, "simulated_mints", collections.StringKey, codec.CollValue[types.Mint](cdc)),
		Operations:     pledgeway.NewOperations(sb, types.OperationsKey, cdc),
		Checked:        collections.NewItem(sb, types.CheckedKey, "checked", codec.CollValue[types.LedgerKey](cdc)),
		RiskOpen:       collections.NewMap(sb, types.RiskOpenKey, "risk_open", collections.StringKey, collections.Uint64Value),
		Unconfirmed:    collections.NewMap(sb, types.UnconfirmedKey, "unconfirmed", pairs, sdk.IntValue),
		Commitments:    collections.NewMap(sb, types.CommitmentsKey, "commitments", collections.BytesKey, collections.StringValue),
	}
	schema, err := sb.Build()
	if err != nil {
		panic(err)
	}
	k.Schema = schema
	return k
}

// SetPrincipalCheck adds a check of the applicant before each spending, for
// lists that the ante handler applies to signers only. The application calls
// it while it wires the keepers.
func (k *Keeper) SetPrincipalCheck(check func(sdk.Context, sdk.AccAddress) error) {
	k.principal = check
}

func found(err error, kind string, id any) error {
	if errors.Is(err, collections.ErrNotFound) {
		return errorsmod.Wrapf(pledgeway.ErrNotFound, "%s %.260v", kind, id)
	}
	return err
}

// GetAccount returns an intermediate account, or pledgeway.ErrNotFound.
func (k *Keeper) GetAccount(ctx sdk.Context, id string) (types.Account, error) {
	a, err := k.Accounts.Get(ctx, id)
	return a, found(err, "account", id)
}

// GetRoute returns a route, or pledgeway.ErrNotFound.
func (k *Keeper) GetRoute(ctx sdk.Context, id string) (types.Route, error) {
	r, err := k.Routes.Get(ctx, id)
	return r, found(err, "route", id)
}

func (k *Keeper) getVersion(ctx sdk.Context, route string, version uint64) (types.RouteVersion, error) {
	v, err := k.Versions.Get(ctx, collections.Join(route, version))
	return v, found(err, "version of route "+route, version)
}

// GetRequest returns a request, or pledgeway.ErrNotFound.
func (k *Keeper) GetRequest(ctx sdk.Context, id string) (types.Request, error) {
	r, err := k.Requests.Get(ctx, id)
	return r, found(err, "request", id)
}

func (k *Keeper) getLedger(ctx sdk.Context, account, denom string) (types.Ledger, error) {
	l, err := k.Ledgers.Get(ctx, collections.Join(account, denom))
	return l, found(err, "ledger of account "+account, denom)
}

func (k *Keeper) setLedger(ctx sdk.Context, l types.Ledger) error {
	return k.Ledgers.Set(ctx, collections.Join(l.Account, l.Denom), l)
}

func (k *Keeper) setLeg(ctx sdk.Context, l types.Leg) error {
	l.UpdatedHeight = ctx.BlockHeight()
	return k.Legs.Set(ctx, collections.Join(l.Request, uint64(l.Index)), l)
}

// job is a request with everything a change to it needs.
type job struct {
	request types.Request
	route   types.Route
	config  types.RouteConfig
	account types.Account
	cctp    *types.Leg
	ibc     types.Leg
}

// load reads a request with its own route version.
func (k *Keeper) load(ctx sdk.Context, id string) (j job, err error) {
	if j.request, err = k.GetRequest(ctx, id); err != nil {
		return j, err
	}
	if j.route, err = k.GetRoute(ctx, j.request.Terms.Route); err != nil {
		return j, err
	}
	v, err := k.getVersion(ctx, j.request.Terms.Route, j.request.Terms.RouteVersion)
	if err != nil {
		return j, err
	}
	j.config = v.Config
	if j.account, err = k.GetAccount(ctx, j.request.Account); err != nil {
		return j, err
	}
	legs, err := k.legs(ctx, id)
	if err != nil {
		return j, err
	}
	if len(legs) == 2 {
		j.cctp = &legs[0]
	}
	j.ibc = legs[len(legs)-1]
	return j, nil
}

// legs returns a request's legs in order.
func (k *Keeper) legs(ctx sdk.Context, request string) ([]types.Leg, error) {
	it, err := k.Legs.Iterate(ctx, collections.NewPrefixedPairRange[string, uint64](request))
	if err != nil {
		return nil, err
	}
	return it.Values()
}

// use consumes an evidence ID. The same evidence cannot be used twice, not
// even for the same request.
func (k *Keeper) use(ctx sdk.Context, id, request string) error {
	if by, err := k.Evidence.Get(ctx, id); err == nil {
		return errorsmod.Wrapf(pledgeway.ErrConflict, "evidence %s was used for request %s", id, by)
	} else if !errors.Is(err, collections.ErrNotFound) {
		return err
	}
	return k.Evidence.Set(ctx, id, request)
}

// atomic runs do in a cached context and keeps its writes and events only
// when it succeeds.
func atomic(ctx sdk.Context, do func(sdk.Context) error) error {
	cached, write := ctx.CacheContext()
	if err := do(cached); err != nil {
		return err
	}
	write()
	return nil
}

func emit(ctx sdk.Context, event, object string, attrs ...sdk.Attribute) {
	ctx.EventManager().EmitEvent(sdk.NewEvent(event,
		sdk.NewAttribute(types.AttributeModuleVersion, types.ModuleVersion),
		sdk.NewAttribute(types.AttributeObjectID, object),
	).AppendAttributes(attrs...))
}
