// Package keeper implements obligations: claims a buyer approves, their one
// funding, and the journal that reconciles what was collected with what was
// remitted.
package keeper

import (
	"errors"
	"strings"

	"cosmossdk.io/collections"
	corestore "cosmossdk.io/core/store"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/codec"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/obligations/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

type (
	pairKey = collections.Pair[string, string]
	// allocationKey is the source, the obligation and the journal entry.
	allocationKey = collections.Triple[string, string, uint64]
)

// Keeper owns the module state. It holds no funds: x/collateral pays the
// supplier, and a transfer goes straight from the payer to the beneficiary.
type Keeper struct {
	authority   string
	bank        expected.Bank
	pool        types.CommunityPool
	policy      expected.Policy
	attestation expected.Attestation
	collateral  expected.Collateral

	Schema collections.Schema
	Params collections.Item[types.Params]
	// Obligations are keyed by namespace and name and are stored without
	// their terms, which never change and would be the larger part of every
	// write.
	Obligations collections.Map[pairKey, types.Obligation]
	Terms       collections.Map[string, types.Terms]
	// Paid is keyed by obligation and tier.
	Paid    collections.Map[collections.Pair[string, uint32], sdkmath.Int]
	Entries collections.Map[collections.Pair[string, uint64], types.JournalEntry]
	// SourceUses hold what was allocated of every receipt, conversion and
	// transfer, whichever operation did it. The allocations themselves are
	// separate, because one receipt can cover any number of obligations.
	SourceUses  collections.Map[string, types.SourceUse]
	Allocations collections.Map[allocationKey, types.Allocation]
	// Support counts, by obligation and source, the postings that rest on a
	// receipt or conversion and are not reversed.
	Support collections.Map[pairKey, uint64]
	// Sweeps are the superseded sources whose exceptions are not all open.
	Sweeps                 collections.Map[string, types.Sweep]
	Transfers              collections.Map[string, types.Transfer]
	Exceptions             collections.Map[uint64, types.Exception]
	ExceptionsByObligation collections.KeySet[collections.Pair[string, uint64]]
	// ExceptionsByCause holds the latest exception of an obligation and a
	// cause.
	ExceptionsByCause collections.Map[pairKey, uint64]
	NextException     collections.Sequence
	Operations        pledgeway.Operations
	// OpenFundings are keyed by reservation and intent.
	OpenFundings collections.KeySet[pairKey]
}

var (
	_ expected.AttestationHooks = (*Keeper)(nil)
	_ expected.ReleaseGuard     = (*Keeper)(nil)
)

// NewKeeper wires the keeper.
func NewKeeper(
	cdc codec.BinaryCodec, store corestore.KVStoreService, bank expected.Bank, pool types.CommunityPool, policy expected.Policy,
	attestation expected.Attestation, collateral expected.Collateral, authority string,
) *Keeper {
	k := &Keeper{authority: authority, bank: bank, pool: pool, policy: policy, attestation: attestation, collateral: collateral}
	sb := collections.NewSchemaBuilder(store)
	pair := collections.PairKeyCodec(collections.StringKey, collections.StringKey)
	numbered := collections.PairKeyCodec(collections.StringKey, collections.Uint64Key)
	k.Params = collections.NewItem(sb, types.ParamsKey, "params", codec.CollValue[types.Params](cdc))
	k.Obligations = collections.NewMap(sb, types.ObligationsKey, "obligations", pair, codec.CollValue[types.Obligation](cdc))
	k.Terms = collections.NewMap(sb, types.TermsKey, "terms", collections.StringKey, codec.CollValue[types.Terms](cdc))
	k.Paid = collections.NewMap(sb, types.PaidKey, "paid", collections.PairKeyCodec(collections.StringKey, collections.Uint32Key), sdk.IntValue)
	k.Entries = collections.NewMap(sb, types.EntriesKey, "entries", numbered, codec.CollValue[types.JournalEntry](cdc))
	k.SourceUses = collections.NewMap(sb, types.SourceUsesKey, "source_uses", collections.StringKey, codec.CollValue[types.SourceUse](cdc))
	k.Allocations = collections.NewMap(sb, types.AllocationsKey, "allocations",
		collections.TripleKeyCodec(collections.StringKey, collections.StringKey, collections.Uint64Key), codec.CollValue[types.Allocation](cdc))
	k.Support = collections.NewMap(sb, types.SupportKey, "support", pair, collections.Uint64Value)
	k.Sweeps = collections.NewMap(sb, types.SweepsKey, "sweeps", collections.StringKey, codec.CollValue[types.Sweep](cdc))
	k.Transfers = collections.NewMap(sb, types.TransfersKey, "transfers", collections.StringKey, codec.CollValue[types.Transfer](cdc))
	k.Exceptions = collections.NewMap(sb, types.ExceptionsKey, "exceptions", collections.Uint64Key, codec.CollValue[types.Exception](cdc))
	k.ExceptionsByObligation = collections.NewKeySet(sb, types.ExceptionsByObligationKey, "exceptions_by_obligation", numbered)
	k.ExceptionsByCause = collections.NewMap(sb, types.ExceptionsByCauseKey, "exceptions_by_cause", pair, collections.Uint64Value)
	k.NextException = collections.NewSequence(sb, types.NextExceptionKey, "next_exception")
	k.Operations = pledgeway.NewOperations(sb, types.OperationsKey, cdc)
	k.OpenFundings = collections.NewKeySet(sb, types.OpenFundingsKey, "open_fundings", pair)
	schema, err := sb.Build()
	if err != nil {
		panic(err)
	}
	k.Schema = schema
	return k
}

func keyOf(id string) pairKey {
	namespace, name, _ := strings.Cut(id, "/")
	return collections.Join(namespace, name)
}

func notFound(err error, what, id string) error {
	if errors.Is(err, collections.ErrNotFound) {
		return errorsmod.Wrapf(pledgeway.ErrNotFound, "%s %.80q", what, id)
	}
	return err
}

// GetObligation returns an obligation with its terms, or
// pledgeway.ErrNotFound.
func (k *Keeper) GetObligation(ctx sdk.Context, id string) (types.Obligation, error) {
	o, err := k.Obligations.Get(ctx, keyOf(id))
	if err == nil {
		o.Terms, err = k.Terms.Get(ctx, id)
	}
	return o, notFound(err, "obligation", id)
}

// save stores everything about an obligation except its terms.
func (k *Keeper) save(ctx sdk.Context, o types.Obligation) error {
	o.Terms = types.Terms{}.Normalize()
	return k.Obligations.Set(ctx, keyOf(o.Id), o)
}

// post adds a journal entry and returns its sequence. The caller saves o.
func (k *Keeper) post(ctx sdk.Context, o *types.Obligation, e types.JournalEntry) (uint64, error) {
	e.Obligation, e.Sequence, e.Height = o.Id, o.NextEntry, ctx.BlockHeight()
	e.Amount, e.SettlementAmount = types.OrZero(e.Amount), types.OrZero(e.SettlementAmount)
	o.NextEntry++
	return e.Sequence, k.Entries.Set(ctx, collections.Join(o.Id, e.Sequence), e)
}

// paid returns what each tier has been paid.
func (k *Keeper) paid(ctx sdk.Context, o types.Obligation) ([]sdkmath.Int, error) {
	paid := make([]sdkmath.Int, len(o.Terms.Waterfall))
	for i := range paid {
		p, err := k.Paid.Get(ctx, collections.Join(o.Id, uint32(i)))
		if errors.Is(err, collections.ErrNotFound) {
			p, err = sdkmath.ZeroInt(), nil
		}
		if err != nil {
			return nil, err
		}
		paid[i] = p
	}
	return paid, nil
}

// complete returns nil when an obligation can close, if its evidence is still
// valid.
func (k *Keeper) complete(ctx sdk.Context, o types.Obligation) error {
	if o.State != types.ObligationState_OBLIGATION_STATE_FUNDED {
		return errorsmod.Wrapf(pledgeway.ErrState, "obligation %s is %s", o.Id, stateName(o.State))
	}
	if o.OpenExceptions > 0 {
		return errorsmod.Wrapf(pledgeway.ErrState, "obligation %s has %d open exceptions", o.Id, o.OpenExceptions)
	}
	paid, err := k.paid(ctx, o)
	if err != nil {
		return err
	}
	return o.Complete(paid)
}

// closeIfComplete closes a funded obligation once nothing is left to do. A
// store error counts as a failure and not as "not yet".
func (k *Keeper) closeIfComplete(ctx sdk.Context, id, operation string) (bool, error) {
	o, err := k.GetObligation(ctx, id)
	if err != nil {
		return false, err
	}
	if err := k.complete(ctx, o); err != nil {
		if errors.Is(err, pledgeway.ErrState) {
			return false, nil
		}
		return false, err
	}
	return k.close(ctx, o, operation)
}

// close closes a complete obligation. If evidence it rests on has become
// invalid, it opens the exceptions for that instead and returns false: news of
// a compromised key can take x/attestation some blocks to deliver.
func (k *Keeper) close(ctx sdk.Context, o types.Obligation, operation string) (bool, error) {
	lost, err := k.unreported(ctx, o)
	if err != nil {
		return false, err
	}
	for _, e := range lost {
		if _, err := k.raise(ctx, &o, e); err != nil {
			return false, err
		}
	}
	if len(lost) > 0 {
		return false, k.save(ctx, o)
	}
	o.State, o.ClosedHeight = types.ObligationState_OBLIGATION_STATE_CLOSED, ctx.BlockHeight()
	if _, err := k.post(ctx, &o, types.JournalEntry{Kind: types.EntryKind_ENTRY_KIND_CLOSED}); err != nil {
		return false, err
	}
	emit(ctx, types.EventClosed, o.Id, operation)
	return true, k.save(ctx, o)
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

// checkText checks a note or reason.
func checkText(field, text string, max uint32) error {
	if text == "" || len(text) > int(max) {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "%s must be 1 to %d bytes", field, max)
	}
	return nil
}

func stateName(s types.ObligationState) string {
	return strings.ToLower(strings.TrimPrefix(s.String(), "OBLIGATION_STATE_"))
}

func attribute(key, value string) sdk.Attribute { return sdk.NewAttribute(key, value) }

// emit writes an event about one object. operation may be empty.
func emit(ctx sdk.Context, event, object, operation string, attributes ...sdk.Attribute) {
	all := []sdk.Attribute{attribute(types.AttributeModuleVersion, types.ModuleVersion), attribute(types.AttributeObjectID, object)}
	if operation != "" {
		all = append(all, attribute(types.AttributeOperationID, operation))
	}
	ctx.EventManager().EmitEvent(sdk.NewEvent(event, append(all, attributes...)...))
}
