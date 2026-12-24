// Package keeper implements controlled inventory: vaults of approved assets,
// reservations for named beneficiaries, guarantee claims, and the one path
// by which a registered handler pays from a reservation.
package keeper

import (
	"errors"

	"cosmossdk.io/collections"
	corestore "cosmossdk.io/core/store"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/codec"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/collateral/types"
	operationalrisktypes "github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	policytypes "github.com/terra-money/core/v2/x/policy/types"
)

type pairKey = collections.Pair[string, string]

// Keeper owns the vaults, their ledgers and their reservations.
type Keeper struct {
	authority string
	policy    expected.Policy
	risk      expected.OperationalRisk
	custody   custody
	escrow    escrow
	hold      hold
	guards    map[string]expected.ReleaseGuard

	Schema       collections.Schema
	Params       collections.Item[types.Params]
	Vaults       collections.Map[string, types.Vault]
	Ledgers      collections.Map[pairKey, types.Ledger] // by vault and denom
	Reservations collections.Map[string, types.Reservation]
	// VaultReservations lists each vault's reservations.
	VaultReservations collections.KeySet[pairKey]
	Claims            collections.Map[pairKey, types.Claim] // by reservation and claim ID
	// OpenClaims holds the amounts of the claims that are open, so that a
	// long history of closed ones costs nothing to check.
	OpenClaims collections.Map[pairKey, sdkmath.Int]
	Receipts   collections.Map[pairKey, types.ConsumeReceipt] // by reservation and operation
	Operations pledgeway.Operations
}

var (
	_ expected.Collateral   = (*Keeper)(nil)
	_ expected.ReleaseGuard = (*Keeper)(nil)
)

// NewKeeper wires the keeper. Guarantees are enabled from the start. Other
// handlers need RegisterHandler.
func NewKeeper(cdc codec.BinaryCodec, store corestore.KVStoreService, bank expected.Bank, policy expected.Policy, risk expected.OperationalRisk, authority string) *Keeper {
	sb := collections.NewSchemaBuilder(store)
	pairs := collections.PairKeyCodec(collections.StringKey, collections.StringKey)
	k := &Keeper{
		authority:         authority,
		policy:            policy,
		risk:              risk,
		guards:            make(map[string]expected.ReleaseGuard),
		Params:            collections.NewItem(sb, types.ParamsKey, "params", codec.CollValue[types.Params](cdc)),
		Vaults:            collections.NewMap(sb, types.VaultsKey, "vaults", collections.StringKey, codec.CollValue[types.Vault](cdc)),
		Ledgers:           collections.NewMap(sb, types.LedgersKey, "ledgers", pairs, codec.CollValue[types.Ledger](cdc)),
		Reservations:      collections.NewMap(sb, types.ReservationsKey, "reservations", collections.StringKey, codec.CollValue[types.Reservation](cdc)),
		VaultReservations: collections.NewKeySet(sb, types.VaultReservationsKey, "vault_reservations", pairs),
		Claims:            collections.NewMap(sb, types.ClaimsKey, "claims", pairs, codec.CollValue[types.Claim](cdc)),
		OpenClaims:        collections.NewMap(sb, types.OpenClaimsKey, "open_claims", pairs, sdk.IntValue),
		Receipts:          collections.NewMap(sb, types.ReceiptsKey, "receipts", pairs, codec.CollValue[types.ConsumeReceipt](cdc)),
		Operations:        pledgeway.NewOperations(sb, types.OperationsKey, cdc),
	}
	k.escrow = newEscrow(sb, bank)
	k.hold = newHold(sb, bank, k.Params)
	k.custody = backends{k.escrow, k.hold}
	schema, err := sb.Build()
	if err != nil {
		panic(err)
	}
	k.Schema = schema
	k.RegisterHandler(expected.HandlerGuarantee, k)
	return k
}

// RegisterHandler enables a handler and names the guard that is asked before
// one of its reservations is released. It panics when the name already has
// another guard.
func (k *Keeper) RegisterHandler(name string, guard expected.ReleaseGuard) {
	if guard == nil {
		panic("collateral: handler " + name + " has no release guard")
	}
	if old, ok := k.guards[name]; ok && old != guard {
		panic("collateral: handler " + name + " is registered twice")
	}
	k.guards[name] = guard
}

// chargeRisk asks the vault's scope about a payment and charges its runtime
// budgets. operation is the one x/policy was given. The receipt says whether
// a payment was made before, so a replay here means that the two disagree.
func (k *Keeper) chargeRisk(ctx sdk.Context, vault, action, operation string, amount sdk.Coin, recipient string) error {
	_, replayed, err := k.risk.AuthorizeAndConsume(ctx, operationalrisktypes.Request{
		Scope: operationalrisktypes.ScopeID(operationalrisktypes.TypeVault, vault), Action: action, Operation: operation,
		Amounts: []operationalrisktypes.Amount{{Measure: amount.Denom, Amount: amount.Amount}}, Terms: []byte(recipient),
	})
	if err == nil && replayed {
		return errorsmod.Wrapf(pledgeway.ErrState, "%s was charged before and has no receipt", operation)
	}
	return err
}

// GetVault returns a vault, or pledgeway.ErrNotFound.
func (k *Keeper) GetVault(ctx sdk.Context, id string) (types.Vault, error) {
	v, err := k.Vaults.Get(ctx, id)
	return v, notFound(err, "vault", id)
}

// GetReservation returns a reservation, or pledgeway.ErrNotFound.
func (k *Keeper) GetReservation(ctx sdk.Context, id string) (types.Reservation, error) {
	r, err := k.Reservations.Get(ctx, id)
	return r, notFound(err, "reservation", id)
}

func notFound(err error, kind, id string) error {
	if errors.Is(err, collections.ErrNotFound) {
		return errorsmod.Wrapf(pledgeway.ErrNotFound, "%s %.260q", kind, id)
	}
	return err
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

// ledger returns a vault's ledger for a denom.
func (k *Keeper) ledger(ctx sdk.Context, vault, denom string) (types.Ledger, error) {
	l, err := k.Ledgers.Get(ctx, collections.Join(vault, denom))
	if errors.Is(err, collections.ErrNotFound) {
		return types.ZeroLedger(vault, denom), nil
	}
	return l, err
}

// adjust changes a ledger. It refuses to reserve more than is credited.
func (k *Keeper) adjust(ctx sdk.Context, vault, denom string, credited, reserved sdkmath.Int) (types.Ledger, error) {
	l, err := k.ledger(ctx, vault, denom)
	if err != nil {
		return l, err
	}
	l.Credited, l.Reserved = l.Credited.Add(credited), l.Reserved.Add(reserved)
	if l.Reserved.IsNegative() || l.Available().IsNegative() {
		return l, errorsmod.Wrapf(pledgeway.ErrInsufficient, "vault %s: %s %s credited, %s reserved", vault, l.Credited, denom, l.Reserved)
	}
	return l, k.Ledgers.Set(ctx, collections.Join(vault, denom), l)
}

// requireAvailable checks that custody can cover an amount.
func (k *Keeper) requireAvailable(ctx sdk.Context, vault types.Vault, amount sdk.Coin) error {
	l, err := k.ledger(ctx, vault.Id, amount.Denom)
	if err != nil {
		return err
	}
	available, err := k.custody.available(ctx, vault, l)
	if err != nil {
		return err
	}
	if available.LT(amount.Amount) {
		return errorsmod.Wrapf(pledgeway.ErrInsufficient, "vault %s has %s%s available, not %s", vault.Id, available, amount.Denom, amount)
	}
	return nil
}

// requireGrant makes a principal other than the vault's owner show a grant.
// A decision can allow an action merely because no rule objects.
func requireGrant(vault types.Vault, principal string, d policytypes.Decision) error {
	if principal != vault.Owner && !d.Granted {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%s is not the owner of vault %s and has no grant", principal, vault.Id)
	}
	return nil
}

func emit(ctx sdk.Context, event, object string, attrs ...sdk.Attribute) {
	ctx.EventManager().EmitEvent(sdk.NewEvent(event,
		sdk.NewAttribute(types.AttributeModuleVersion, types.ModuleVersion),
		sdk.NewAttribute(types.AttributeObjectID, object),
	).AppendAttributes(attrs...))
}
