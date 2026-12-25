// Package keeper stops registered classes of operations when a committed
// signal, a shared budget or a guardian says so, and lets an independent
// authority recover them after a delay. It never holds or moves funds, and it
// grants no authority: x/policy decides who may act.
package keeper

import (
	"errors"
	"slices"

	"cosmossdk.io/collections"
	collcodec "cosmossdk.io/collections/codec"
	corestore "cosmossdk.io/core/store"
	errorsmod "cosmossdk.io/errors"
	"github.com/cosmos/cosmos-sdk/codec"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

type (
	pairKey      = collections.Pair[string, string]
	operationKey = collections.Triple[string, string, string]
	recordKey    = collections.Triple[string, string, uint64]
	openKey      = collections.Triple[string, uint64, string]
)

// Keeper owns the scopes and everything recorded about them.
type Keeper struct {
	authority string
	policy    expected.Policy
	contracts types.Contracts
	subjects  map[string]types.Subjects
	// natives lists the codes that modules were given a handle for.
	natives map[string][]string

	Schema   collections.Schema
	Params   collections.Item[types.Params]
	Scopes   collections.Map[string, types.Scope]
	Versions collections.Map[collections.Pair[string, uint64], types.ScopeVersion]
	// Pending holds the one version of a scope that waits.
	Pending collections.Map[string, types.PendingVersion]
	// Children lists the scopes under each parent.
	Children collections.KeySet[pairKey]
	Streams  collections.Map[pairKey, types.Stream] // by scope and stream
	Records  collections.Map[recordKey, types.SignalRecord]
	Usages   collections.Map[pairKey, types.BudgetUsage] // by scope and budget
	// Reached marks the budget triggers that the next block has to trip.
	Reached collections.Map[pairKey, types.Reached] // by scope and trigger
	// Operations are keyed by scope, canonical action and operation.
	Operations collections.Map[operationKey, types.Operation]
	// Legs finds the operation that reserved a leg of a scope.
	Legs collections.Map[pairKey, pairKey]
	// Open lists the reservations without an outcome by height, once under
	// the scope and once under each budget they hold.
	Open            collections.KeySet[openKey]
	Incidents       collections.Map[uint64, types.Incident]
	ScopeIncidents  collections.KeySet[collections.Pair[string, uint64]]
	Reconciliations collections.Map[string, types.Reconciliation]
	Recoveries      collections.Map[uint64, types.Recovery]
	// Due lists the scopes that the start of a block looks at.
	Due          collections.KeySet[collections.Pair[int64, string]]
	NextIncident collections.Item[uint64]
	NextRecovery collections.Item[uint64]
}

// NewKeeper wires the keeper. Contracts can be handlers only after
// SetContracts, and modules only through For.
func NewKeeper(cdc codec.BinaryCodec, store corestore.KVStoreService, policy expected.Policy, authority string) *Keeper {
	sb := collections.NewSchemaBuilder(store)
	pairs := collections.PairKeyCodec(collections.StringKey, collections.StringKey)
	versioned := collections.PairKeyCodec(collections.StringKey, collections.Uint64Key)
	k := &Keeper{
		authority: authority,
		policy:    policy,
		subjects:  map[string]types.Subjects{},
		natives:   map[string][]string{},

		Params:   collections.NewItem(sb, types.ParamsKey, "params", codec.CollValue[types.Params](cdc)),
		Scopes:   collections.NewMap(sb, types.ScopesKey, "scopes", collections.StringKey, codec.CollValue[types.Scope](cdc)),
		Versions: collections.NewMap(sb, types.VersionsKey, "versions", versioned, codec.CollValue[types.ScopeVersion](cdc)),
		Pending:  collections.NewMap(sb, types.PendingVersionsKey, "pending_versions", collections.StringKey, codec.CollValue[types.PendingVersion](cdc)),
		Children: collections.NewKeySet(sb, types.ChildrenKey, "children", pairs),
		Streams:  collections.NewMap(sb, types.StreamsKey, "streams", pairs, codec.CollValue[types.Stream](cdc)),
		Records: collections.NewMap(sb, types.SignalRecordsKey, "signal_records",
			collections.TripleKeyCodec(collections.StringKey, collections.StringKey, collections.Uint64Key), codec.CollValue[types.SignalRecord](cdc)),
		Usages:  collections.NewMap(sb, types.UsagesKey, "usages", pairs, codec.CollValue[types.BudgetUsage](cdc)),
		Reached: collections.NewMap(sb, types.ReachedKey, "reached", pairs, codec.CollValue[types.Reached](cdc)),
		Operations: collections.NewMap(sb, types.OperationsKey, "operations",
			collections.TripleKeyCodec(collections.StringKey, collections.StringKey, collections.StringKey), codec.CollValue[types.Operation](cdc)),
		Legs: collections.NewMap(sb, types.LegsKey, "legs", pairs, collcodec.KeyToValueCodec(pairs)),
		Open: collections.NewKeySet(sb, types.ReservationsKey, "reservations",
			collections.TripleKeyCodec(collections.StringKey, collections.Uint64Key, collections.StringKey)),
		Incidents:       collections.NewMap(sb, types.IncidentsKey, "incidents", collections.Uint64Key, codec.CollValue[types.Incident](cdc)),
		ScopeIncidents:  collections.NewKeySet(sb, types.ScopeIncidentsKey, "scope_incidents", versioned),
		Reconciliations: collections.NewMap(sb, types.ReconciliationsKey, "reconciliations", collections.StringKey, codec.CollValue[types.Reconciliation](cdc)),
		Recoveries:      collections.NewMap(sb, types.RecoveriesKey, "recoveries", collections.Uint64Key, codec.CollValue[types.Recovery](cdc)),
		Due:             collections.NewKeySet(sb, types.DueKey, "due", collections.PairKeyCodec(collections.Int64Key, collections.StringKey)),
		NextIncident:    collections.NewItem(sb, types.NextIncidentKey, "next_incident", collections.Uint64Value),
		NextRecovery:    collections.NewItem(sb, types.NextRecoveryKey, "next_recovery", collections.Uint64Value),
	}
	schema, err := sb.Build()
	if err != nil {
		panic(err)
	}
	k.Schema = schema
	return k
}

// SetContracts lets contracts be handlers.
func (k *Keeper) SetContracts(contracts types.Contracts) { k.contracts = contracts }

// RegisterSubjects makes the owner of an object the only account that can
// register a scope of this type for it. Without it, the namespace owner's
// signature decides who the application owner is.
func (k *Keeper) RegisterSubjects(scopeType string, subjects types.Subjects) {
	k.subjects[scopeType] = subjects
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

func lookup[K, V any](ctx sdk.Context, m collections.Map[K, V], key K) (V, bool, error) {
	v, err := m.Get(ctx, key)
	if errors.Is(err, collections.ErrNotFound) {
		return v, false, nil
	}
	return v, err == nil, err
}

// notFound turns a missing entry into the shared error.
func notFound(err error, format string, args ...any) error {
	if errors.Is(err, collections.ErrNotFound) {
		return errorsmod.Wrapf(pledgeway.ErrNotFound, format, args...)
	}
	return err
}

func next(ctx sdk.Context, item collections.Item[uint64]) (uint64, error) {
	id, err := item.Get(ctx)
	if err != nil {
		return 0, err
	}
	return id, item.Set(ctx, id+1)
}

// live is a scope with its current version, up to date for this block.
type live struct {
	types.Scope
	v types.ScopeVersion
}

// load returns a scope after applying whatever became due: a waiting version
// or the lapse of a recovery request. The start of each block does the same,
// but a backlog there must not change what applies.
func (k *Keeper) load(ctx sdk.Context, id string) (*live, error) {
	s, err := k.Scopes.Get(ctx, id)
	if err != nil {
		return nil, notFound(err, "scope %.80q", id)
	}
	l := &live{Scope: s}
	if l.v, err = k.Versions.Get(ctx, collections.Join(id, s.Version)); err != nil {
		return nil, err
	}
	if err := k.activateDue(ctx, l); err != nil {
		return nil, err
	}
	return l, k.lapse(ctx, l)
}

func (k *Keeper) save(ctx sdk.Context, l *live) error { return k.Scopes.Set(ctx, l.Id, l.Scope) }

func (k *Keeper) schedule(ctx sdk.Context, height int64, scope string) error {
	return k.Due.Set(ctx, collections.Join(height, scope))
}

// BeginBlocker applies what became due and records the trips whose triggers
// were reached by effects in earlier blocks. An effect cannot record its own
// trip, because the trip would be lost if the effect failed.
func (k *Keeper) BeginBlocker(ctx sdk.Context) error {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	it, err := k.Due.Iterate(ctx, collections.NewPrefixUntilPairRange[int64, string](ctx.BlockHeight()))
	if err != nil {
		return err
	}
	var due []collections.Pair[int64, string]
	for ; it.Valid() && len(due) < int(params.MaxDuePerBlock); it.Next() {
		key, err := it.Key()
		if err != nil {
			return errors.Join(err, it.Close())
		}
		due = append(due, key)
	}
	if err := it.Close(); err != nil {
		return err
	}
	for _, key := range due {
		if err := k.Due.Remove(ctx, key); err != nil {
			return err
		}
		if err := atomic(ctx, func(ctx sdk.Context) error {
			l, err := k.load(ctx, key.K2())
			if err != nil {
				return err
			}
			_, err = k.tripReached(ctx, l, "", nil)
			return err
		}); err != nil {
			// What applies is computed again at every effect, so one scope's
			// failure here must not stop the chain.
			ctx.Logger().Error("operational risk scope could not be updated", "scope", key.K2(), "error", err)
		}
	}
	return nil
}

// caller identifies the signer of a message by the code it runs now. An
// ordinary account has none.
func (k *Keeper) caller(ctx sdk.Context, signer string) (types.Handler, error) {
	address, err := pledgeway.Address("handler", signer)
	if err != nil {
		return types.Handler{}, err
	}
	h := types.Handler{Address: signer}
	if k.contracts != nil {
		h.Code, _ = k.contracts.ContractCode(ctx, address)
	}
	return h, nil
}

// known checks that a handler is a contract or a module, and optionally that
// it runs the registered code already.
func (k *Keeper) known(ctx sdk.Context, h types.Handler, running bool) error {
	codes, native := k.natives[h.Address]
	if !native {
		c, err := k.caller(ctx, h.Address)
		if err != nil {
			return err
		}
		if c.Code == "" {
			return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "handler %s is neither a contract nor a module of this chain", h.Address)
		}
		codes = []string{c.Code}
	}
	if running && !slices.Contains(codes, h.Code) {
		return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "handler %s does not run %s", h.Address, h.Code)
	}
	return nil
}
