// Package keeper runs scheduled work that others pay for. A clock divides
// heights or time into epochs, a ledger gives each epoch a snapshot of weights,
// and a job names the registered handler, the window and the reward. Nothing
// here runs in a block hook: work is done when a keeper asks for it, and what
// a keeper can choose is only when.
package keeper

import (
	"errors"

	"cosmossdk.io/collections"
	corestore "cosmossdk.io/core/store"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/codec"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"

	"github.com/terra-money/core/v2/x/jobs/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

type (
	epochKey      = collections.Pair[string, uint64]
	pairKey       = collections.Pair[string, string]
	entryKey      = collections.Triple[string, string, int64]
	claimKey      = collections.Triple[string, uint64, string]
	totalKey      = collections.Pair[string, int64]
	intMap[K any] = collections.Map[K, sdkmath.Int]
)

// Keeper owns clocks, ledgers, jobs and what became of each epoch. Money only
// passes through its account.
type Keeper struct {
	authority  string
	address    sdk.AccAddress
	accounts   types.Accounts
	bank       expected.Bank
	policy     expected.Policy
	collateral expected.Collateral
	handlers   map[string]expected.JobHandler

	Schema  collections.Schema
	Params  collections.Item[types.Params]
	Clocks  collections.Map[string, types.Clock]
	Ledgers collections.Map[string, types.Ledger]
	// Weights are keyed by ledger, member and the position they hold from.
	// Totals are the sums of a ledger, and Members all it ever had.
	Weights intMap[entryKey]
	Totals  intMap[totalKey]
	Members collections.KeySet[pairKey]
	Jobs    collections.Map[string, types.Job]
	// Busy holds the job whose handler or payment is under way, so that a call
	// back from there cannot change it. It is empty between transactions.
	Busy       collections.KeySet[string]
	Executions collections.Map[epochKey, types.Execution]
	// Bindings are keyed by reservation.
	Bindings collections.Map[string, types.Binding]
	Votes    collections.Map[epochKey, types.Vote]
	Pools    collections.Map[epochKey, types.Pool]
	// OpenPools are the pools whose rest was not given back, and Outstanding
	// is what those of a job still owe.
	OpenPools   collections.KeySet[epochKey]
	Outstanding intMap[string]
	Claims      collections.Map[claimKey, types.Claim]
}

var _ expected.ReleaseGuard = (*Keeper)(nil)

// NewKeeper wires the keeper with its own two handlers. The application adds
// others with RegisterHandler, and registers the keeper with x/collateral
// under expected.HandlerJobPay.
func NewKeeper(cdc codec.BinaryCodec, store corestore.KVStoreService, accounts types.Accounts, bank expected.Bank, policy expected.Policy, funds expected.Collateral, authority string) *Keeper {
	sb := collections.NewSchemaBuilder(store)
	byEpoch := collections.PairKeyCodec(collections.StringKey, collections.Uint64Key)
	k := &Keeper{
		authority: authority, address: authtypes.NewModuleAddress(types.ModuleName), accounts: accounts, bank: bank, policy: policy, collateral: funds,
		handlers: map[string]expected.JobHandler{},

		Params:  collections.NewItem(sb, types.ParamsKey, "params", codec.CollValue[types.Params](cdc)),
		Clocks:  collections.NewMap(sb, types.ClocksKey, "clocks", collections.StringKey, codec.CollValue[types.Clock](cdc)),
		Ledgers: collections.NewMap(sb, types.LedgersKey, "ledgers", collections.StringKey, codec.CollValue[types.Ledger](cdc)),
		Weights: collections.NewMap(sb, types.WeightsKey, "weights",
			collections.TripleKeyCodec(collections.StringKey, collections.StringKey, collections.Int64Key), sdk.IntValue),
		Totals:      collections.NewMap(sb, types.TotalsKey, "totals", collections.PairKeyCodec(collections.StringKey, collections.Int64Key), sdk.IntValue),
		Members:     collections.NewKeySet(sb, types.MembersKey, "members", collections.PairKeyCodec(collections.StringKey, collections.StringKey)),
		Jobs:        collections.NewMap(sb, types.JobsKey, "jobs", collections.StringKey, codec.CollValue[types.Job](cdc)),
		Busy:        collections.NewKeySet(sb, types.BusyKey, "busy", collections.StringKey),
		Executions:  collections.NewMap(sb, types.ExecutionsKey, "executions", byEpoch, codec.CollValue[types.Execution](cdc)),
		Bindings:    collections.NewMap(sb, types.BindingsKey, "bindings", collections.StringKey, codec.CollValue[types.Binding](cdc)),
		Votes:       collections.NewMap(sb, types.VotesKey, "votes", byEpoch, codec.CollValue[types.Vote](cdc)),
		Pools:       collections.NewMap(sb, types.PoolsKey, "pools", byEpoch, codec.CollValue[types.Pool](cdc)),
		OpenPools:   collections.NewKeySet(sb, types.OpenPoolsKey, "open_pools", byEpoch),
		Outstanding: collections.NewMap(sb, types.OutstandingKey, "outstanding", collections.StringKey, sdk.IntValue),
		Claims: collections.NewMap(sb, types.ClaimsKey, "claims",
			collections.TripleKeyCodec(collections.StringKey, collections.Uint64Key, collections.StringKey), codec.CollValue[types.Claim](cdc)),
	}
	schema, err := sb.Build()
	if err != nil {
		panic(err)
	}
	k.Schema = schema
	k.RegisterHandler(expected.HandlerVote, voteHandler{k})
	k.RegisterHandler(expected.HandlerShare, shareHandler{k})
	return k
}

// RegisterHandler adds code that jobs can name. The application calls it
// before any block is processed.
func (k *Keeper) RegisterHandler(name string, h expected.JobHandler) {
	if _, ok := k.handlers[name]; ok {
		panic("job handler " + name + " is registered twice")
	}
	k.handlers[name] = h
}

func (k *Keeper) handler(name string) (expected.JobHandler, error) {
	h, ok := k.handlers[name]
	if !ok {
		return nil, errorsmod.Wrapf(pledgeway.ErrNotAllowed, "no job handler %.80q is registered", name)
	}
	return h, nil
}

func found[V any](v V, err error, kind, id string) (V, error) {
	if errors.Is(err, collections.ErrNotFound) {
		return v, errorsmod.Wrapf(pledgeway.ErrNotFound, "%s %.200q", kind, id)
	}
	return v, err
}

// GetClock returns a clock, or pledgeway.ErrNotFound.
func (k *Keeper) GetClock(ctx sdk.Context, id string) (types.Clock, error) {
	v, err := k.Clocks.Get(ctx, id)
	return found(v, err, "clock", id)
}

// GetLedger returns a ledger, or pledgeway.ErrNotFound.
func (k *Keeper) GetLedger(ctx sdk.Context, id string) (types.Ledger, error) {
	v, err := k.Ledgers.Get(ctx, id)
	return found(v, err, "ledger", id)
}

// GetJob returns a job, or pledgeway.ErrNotFound.
func (k *Keeper) GetJob(ctx sdk.Context, id string) (types.Job, error) {
	v, err := k.Jobs.Get(ctx, id)
	return found(v, err, "job", id)
}

// GetExecution tells what became of an epoch, or returns
// pledgeway.ErrNotFound.
func (k *Keeper) GetExecution(ctx sdk.Context, job string, epoch uint64) (types.Execution, error) {
	v, err := k.Executions.Get(ctx, collections.Join(job, epoch))
	return found(v, err, "execution", types.OperationID(job, epoch))
}

// GetPool returns the pool of an epoch, or pledgeway.ErrNotFound.
func (k *Keeper) GetPool(ctx sdk.Context, job string, epoch uint64) (types.Pool, error) {
	v, err := k.Pools.Get(ctx, collections.Join(job, epoch))
	return found(v, err, "pool", types.OperationID(job, epoch))
}

func intOrZero(v sdkmath.Int, err error) (sdkmath.Int, error) {
	if errors.Is(err, collections.ErrNotFound) {
		return sdkmath.ZeroInt(), nil
	}
	return v, err
}

// requireNamespace checks that owner owns the namespace of a new object.
func (k *Keeper) requireNamespace(ctx sdk.Context, owner, id string) error {
	address, err := pledgeway.Address("owner", owner)
	if err != nil {
		return err
	}
	holder, err := k.policy.NamespaceOwner(ctx, pledgeway.Namespace(id))
	if err != nil {
		return err
	}
	if !holder.Equals(address) {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%s does not own the namespace of %s", owner, id)
	}
	return nil
}

func unused(has bool, err error, kind, id string) error {
	if err == nil && has {
		return errorsmod.Wrapf(pledgeway.ErrConflict, "%s %s exists", kind, id)
	}
	return err
}

// atomically keeps the writes and events of do only when it succeeds, so a
// caller that carries on after an error commits nothing of it.
func atomically(ctx sdk.Context, do func(sdk.Context) error) error {
	cached, write := ctx.CacheContext()
	if err := do(cached); err != nil {
		return err
	}
	write()
	return nil
}

func attribute(key, value string) sdk.Attribute { return sdk.NewAttribute(key, value) }

func emit(ctx sdk.Context, event, object string, attributes ...sdk.Attribute) {
	ctx.EventManager().EmitEvent(sdk.NewEvent(event, append([]sdk.Attribute{
		attribute(types.AttributeModuleVersion, types.ModuleVersion),
		attribute(types.AttributeObjectID, object),
	}, attributes...)...))
}
