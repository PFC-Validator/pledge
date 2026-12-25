// Package keeper runs pools whose depositors own shares: deposits, exits,
// loans, trades and the reserve that subsidizes them. Every coin is held in
// x/collateral. A pool's worth comes from its own record and never from an
// account balance. The package also has issuers, which mint a denom under a
// ceiling and share nothing with the pools.
package keeper

import (
	"errors"
	"strconv"

	"cosmossdk.io/collections"
	corestore "cosmossdk.io/core/store"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/codec"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	policy "github.com/terra-money/core/v2/x/policy/types"
	"github.com/terra-money/core/v2/x/vaults/types"
)

type (
	pairKey    = collections.Pair[string, string]
	requestKey = collections.Pair[string, uint64]
	// queueKey is a pool, a request kind and a request ID.
	queueKey = collections.Triple[string, int32, uint64]
	// ownerKey is a pool, an owner and a request ID.
	ownerKey = collections.Triple[string, string, uint64]
)

// Keeper owns the pools and the issuers.
type Keeper struct {
	authority  string
	bank       expected.Bank
	custody    expected.PoolCustody
	prices     expected.ReferencePrices
	issuance   expected.DenomIssuance
	policy     expected.Policy
	namespaces expected.Namespaces

	Schema collections.Schema
	Params collections.Item[types.Params]
	Pools  collections.Map[string, types.Pool]
	// Shares are keyed by pool and owner.
	Shares   collections.Map[pairKey, types.Shares]
	Requests collections.Map[requestKey, types.Request]
	// Queue holds the pending requests.
	Queue collections.KeySet[queueKey]
	// OpenByOwner holds the requests that are pending or have something to pay.
	OpenByOwner collections.KeySet[ownerKey]
	// WaitingPools holds the pools with a queue.
	WaitingPools collections.KeySet[string]
	// NextPool is where the end of the next block goes on.
	NextPool collections.Item[string]
	// Lines are keyed by pool and borrower.
	Lines   collections.Map[pairKey, types.Line]
	Issuers collections.Map[string, types.Issuer]
	// Minters are keyed by issuer and account.
	Minters    collections.Map[pairKey, types.Minter]
	Operations pledgeway.Operations
}

// NewKeeper wires the keeper. namespaces is x/policy's Msg server, from which
// InitGenesis takes the namespace of the pools' custody.
func NewKeeper(
	cdc codec.BinaryCodec, store corestore.KVStoreService, bank expected.Bank, custody expected.PoolCustody,
	prices expected.ReferencePrices, issuance expected.DenomIssuance, policy expected.Policy, namespaces expected.Namespaces, authority string,
) *Keeper {
	sb := collections.NewSchemaBuilder(store)
	pair := collections.PairKeyCodec(collections.StringKey, collections.StringKey)
	k := &Keeper{
		authority: authority, bank: bank, custody: custody, prices: prices, issuance: issuance, policy: policy, namespaces: namespaces,
		Params:   collections.NewItem(sb, types.ParamsKey, "params", codec.CollValue[types.Params](cdc)),
		Pools:    collections.NewMap(sb, types.PoolsKey, "pools", collections.StringKey, codec.CollValue[types.Pool](cdc)),
		Shares:   collections.NewMap(sb, types.SharesKey, "shares", pair, codec.CollValue[types.Shares](cdc)),
		Requests: collections.NewMap(sb, types.RequestsKey, "requests", collections.PairKeyCodec(collections.StringKey, collections.Uint64Key), codec.CollValue[types.Request](cdc)),
		Queue: collections.NewKeySet(sb, types.QueueKey, "queue",
			collections.TripleKeyCodec(collections.StringKey, collections.Int32Key, collections.Uint64Key)),
		OpenByOwner: collections.NewKeySet(sb, types.OpenByOwnerKey, "open_by_owner",
			collections.TripleKeyCodec(collections.StringKey, collections.StringKey, collections.Uint64Key)),
		WaitingPools: collections.NewKeySet(sb, types.WaitingPoolsKey, "waiting_pools", collections.StringKey),
		NextPool:     collections.NewItem(sb, types.NextPoolKey, "next_pool", collections.StringValue),
		Lines:        collections.NewMap(sb, types.LinesKey, "lines", pair, codec.CollValue[types.Line](cdc)),
		Issuers:      collections.NewMap(sb, types.IssuersKey, "issuers", collections.StringKey, codec.CollValue[types.Issuer](cdc)),
		Minters:      collections.NewMap(sb, types.MintersKey, "minters", pair, codec.CollValue[types.Minter](cdc)),
		Operations:   pledgeway.NewOperations(sb, types.OperationsKey, cdc),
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

// moving marks the context of a transfer.
type moving struct{}

// refuseReentry stops a denom's send hook, which can be a contract, from
// changing the module's records in the middle of a transfer it is part of.
func refuseReentry(ctx sdk.Context) error {
	if ctx.Value(moving{}) != nil {
		return errorsmod.Wrap(pledgeway.ErrState, "a send hook cannot use the pools")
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

// response is a generated response message.
type response interface {
	pledgeway.Marshaler
	Unmarshal([]byte) error
}

// once runs an operation the first time its signer sends it, all or nothing.
func (k *Keeper) once(ctx sdk.Context, signer, operation string, msg pledgeway.Marshaler, res response, do func(sdk.Context) error) error {
	if _, err := pledgeway.Address("signer", signer); err != nil {
		return err
	}
	return atomic(ctx, func(ctx sdk.Context) error {
		return k.Operations.Once(ctx, signer, operation, msg, res, func() error { return do(ctx) })
	})
}

// pool returns a pool as it is at the block's time.
func (k *Keeper) pool(ctx sdk.Context, id string) (types.Pool, error) {
	p, err := k.Pools.Get(ctx, id)
	if err != nil {
		return p, notFound(err, "pool %.260q", id)
	}
	if subsidy := p.Accrue(ctx.BlockTime().Unix()); subsidy.IsPositive() {
		emit(ctx, types.EventReserveDrawn, p.Id,
			attribute(types.AttributeAmount, subsidy.String()), attribute(types.AttributeRemaining, p.Reserve.String()))
	}
	return p, nil
}

func (k *Keeper) managed(ctx sdk.Context, manager, id string) (types.Pool, error) {
	p, err := k.pool(ctx, id)
	if err == nil && p.Manager != manager {
		err = errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%.80q does not manage pool %s", manager, p.Id)
	}
	return p, err
}

func (k *Keeper) setPool(ctx sdk.Context, p types.Pool) error { return k.Pools.Set(ctx, p.Id, p) }

// ownNamespace checks who may create an object.
func (k *Keeper) ownNamespace(ctx sdk.Context, owner, id string) (sdk.AccAddress, error) {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	namespace, _, err := pledgeway.ParseRef(id, params.MaxIdLength)
	if err != nil {
		return nil, err
	}
	if _, err := pledgeway.Address("owner", owner); err != nil {
		return nil, err
	}
	got, err := k.policy.NamespaceOwner(ctx, namespace)
	if err != nil {
		return nil, err
	}
	if got.String() != owner {
		return nil, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%s does not own namespace %s", owner, namespace)
	}
	return got, nil
}

// CreatePool opens an empty pool and its vault in x/collateral. The same
// request again changes nothing.
func (k *Keeper) CreatePool(ctx sdk.Context, msg *types.MsgCreatePool) (types.Pool, error) {
	owner, err := k.ownNamespace(ctx, msg.Manager, msg.Id)
	if err != nil {
		return types.Pool{}, err
	}
	params, err := k.Params.Get(ctx)
	if err != nil {
		return types.Pool{}, err
	}
	if err := msg.Terms.Validate(params); err != nil {
		return types.Pool{}, err
	}
	p := types.NewPool(msg.Id, msg.Manager, types.CustodyVault(msg.Id), msg.Terms, ctx.BlockHeight(), ctx.BlockTime().Unix())
	old, err := k.Pools.Get(ctx, p.Id)
	if err == nil {
		same, err := equal(&old.Terms, &p.Terms)
		if err == nil && (!same || old.Manager != p.Manager) {
			err = errorsmod.Wrapf(pledgeway.ErrConflict, "pool %s", p.Id)
		}
		return old, err
	}
	if !errors.Is(err, collections.ErrNotFound) {
		return p, err
	}
	return p, atomic(ctx, func(ctx sdk.Context) error {
		// Otherwise someone else could write the pool's first rules.
		if err := k.policy.ClaimScope(ctx, p.Id, owner); err != nil {
			return err
		}
		if err := k.createCustody(ctx, p); err != nil {
			return err
		}
		emit(ctx, types.EventPoolCreated, p.Id, attribute(types.AttributeManager, p.Manager))
		return k.setPool(ctx, p)
	})
}

// equal compares two messages by their encoding.
func equal(a, b pledgeway.Marshaler) (bool, error) {
	x, err := a.Marshal()
	if err != nil {
		return false, err
	}
	y, err := b.Marshal()
	return string(x) == string(y), err
}

// CloseDeposits stops or allows new deposits.
func (k *Keeper) CloseDeposits(ctx sdk.Context, msg *types.MsgCloseDeposits) error {
	return atomic(ctx, func(ctx sdk.Context) error {
		p, err := k.managed(ctx, msg.Manager, msg.Pool)
		if err != nil {
			return err
		}
		p.DepositsClosed = msg.Closed
		emit(ctx, types.EventDepositsClosed, p.Id, attribute(types.AttributeState, strconv.FormatBool(msg.Closed)))
		return k.setPool(ctx, p)
	})
}

// authorize asks x/policy in the scope of the pool or issuer. Its own rules on
// who may act come from the module; a policy can only narrow them.
func (k *Keeper) authorize(ctx sdk.Context, scope, action, principal, recipient string, amount sdk.Coin, operation string) error {
	_, err := k.policy.Authorize(ctx, policy.Action{
		Scope: scope, Action: action, Principal: principal, Signer: principal, Denom: amount.Denom, Amount: amount.Amount,
		Recipient: recipient, Operation: action + "/" + scope + "/" + operation,
	})
	return err
}

func attribute(key, value string) sdk.Attribute { return sdk.NewAttribute(key, value) }

func emit(ctx sdk.Context, event, object string, attributes ...sdk.Attribute) {
	ctx.EventManager().EmitEvent(sdk.NewEvent(event, append([]sdk.Attribute{
		attribute(types.AttributeModuleVersion, types.ModuleVersion),
		attribute(types.AttributeObjectID, object),
	}, attributes...)...))
}

func zero() sdkmath.Int { return sdkmath.ZeroInt() }
