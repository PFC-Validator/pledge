// Package keeper settles the charges of services. A payer signs an x/intents
// intent for one charge. Its fill pays the payee from a reservation in
// x/collateral and leaves a receipt that never changes. A charge has at most
// one receipt, so no retry can pay it again.
package keeper

import (
	"errors"

	"cosmossdk.io/collections"
	collcodec "cosmossdk.io/collections/codec"
	corestore "cosmossdk.io/core/store"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/codec"
	sdk "github.com/cosmos/cosmos-sdk/types"

	collateral "github.com/terra-money/core/v2/x/collateral/types"
	"github.com/terra-money/core/v2/x/payments/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

type (
	pairKey   = collections.Pair[string, string]
	tripleKey = collections.Triple[string, string, string]
)

// Keeper owns the receipts. It holds no funds.
type Keeper struct {
	authority  string
	policy     expected.Policy
	collateral expected.Collateral
	intents    types.Intents

	Schema collections.Schema
	Params collections.Item[types.Params]
	// OfferKeys maps a payee to the key it signs charges with.
	OfferKeys collections.Map[string, types.OfferKey]
	// Payments are keyed by payee and charge ID.
	Payments collections.Map[pairKey, types.Payment]
	// Authorizations maps the intent that paid to its charge.
	Authorizations collections.Map[string, pairKey]
	// Refunded is how much of a charge went back.
	Refunded collections.Map[pairKey, sdkmath.Int]
	// Open holds the accepted intents that have not paid.
	Open collections.Map[string, types.OpenAuthorization]
	// OpenByCharge is keyed by payee, charge ID and intent.
	OpenByCharge collections.KeySet[tripleKey]
	// OpenByReservation is keyed by reservation and intent.
	OpenByReservation collections.KeySet[pairKey]
}

var _ expected.ReleaseGuard = (*Keeper)(nil)

// NewKeeper wires the keeper. The application registers SettleHandler with
// x/intents and the keeper with x/collateral, both under
// expected.HandlerSettle.
func NewKeeper(cdc codec.BinaryCodec, store corestore.KVStoreService, policy expected.Policy, funds expected.Collateral, intents types.Intents, authority string) *Keeper {
	sb := collections.NewSchemaBuilder(store)
	k := &Keeper{
		authority: authority, policy: policy, collateral: funds, intents: intents,
		Params:         collections.NewItem(sb, types.ParamsKey, "params", codec.CollValue[types.Params](cdc)),
		OfferKeys:      collections.NewMap(sb, types.OfferKeysKey, "offer_keys", collections.StringKey, codec.CollValue[types.OfferKey](cdc)),
		Payments:       collections.NewMap(sb, types.PaymentsKey, "payments", types.ChargeKeyCodec, codec.CollValue[types.Payment](cdc)),
		Authorizations: collections.NewMap(sb, types.AuthorizationsKey, "authorizations", collections.StringKey, collcodec.KeyToValueCodec(types.ChargeKeyCodec)),
		Refunded:       collections.NewMap(sb, types.RefundedKey, "refunded", types.ChargeKeyCodec, sdk.IntValue),
		Open:           collections.NewMap(sb, types.OpenKey, "open", collections.StringKey, codec.CollValue[types.OpenAuthorization](cdc)),
		OpenByCharge: collections.NewKeySet(sb, types.OpenByChargeKey, "open_by_charge",
			collections.TripleKeyCodec(collections.StringKey, collections.StringKey, collections.StringKey)),
		OpenByReservation: collections.NewKeySet(sb, types.OpenByReservationKey, "open_by_reservation",
			collections.PairKeyCodec(collections.StringKey, collections.StringKey)),
	}
	schema, err := sb.Build()
	if err != nil {
		panic(err)
	}
	k.Schema = schema
	return k
}

// GetPayment returns the receipt of a charge, or pledgeway.ErrNotFound.
func (k *Keeper) GetPayment(ctx sdk.Context, payee, charge string) (types.Payment, error) {
	p, err := k.Payments.Get(ctx, collections.Join(payee, charge))
	if errors.Is(err, collections.ErrNotFound) {
		return p, errorsmod.Wrapf(pledgeway.ErrNotFound, "payment of charge %.200q", payee+"/"+charge)
	}
	return p, err
}

func (k *Keeper) refunded(ctx sdk.Context, payee, charge string) (sdkmath.Int, error) {
	v, err := k.Refunded.Get(ctx, collections.Join(payee, charge))
	if errors.Is(err, collections.ErrNotFound) {
		return sdkmath.ZeroInt(), nil
	}
	return v, err
}

// SetOfferKey replaces or removes a payee's key.
func (k *Keeper) SetOfferKey(ctx sdk.Context, payee string, publicKey []byte) error {
	if _, err := pledgeway.Address("payee", payee); err != nil {
		return err
	}
	if len(publicKey) == 0 {
		if err := k.OfferKeys.Remove(ctx, payee); err != nil {
			return err
		}
	} else {
		key := types.OfferKey{Payee: payee, PublicKey: publicKey}
		if err := key.Validate(); err != nil {
			return err
		}
		if err := k.OfferKeys.Set(ctx, payee, key); err != nil {
			return err
		}
	}
	emit(ctx, types.EventOfferKeySet, payee, attribute(types.AttributePublicKey, hexString(publicKey)))
	return nil
}

// CanRelease refuses while an intent that may still use the reservation is
// open. Only the payer can open one, and it can cancel it.
func (k *Keeper) CanRelease(ctx sdk.Context, reservation collateral.Reservation) error {
	it, err := k.OpenByReservation.Iterate(ctx, collections.NewPrefixedPairRange[string, string](reservation.Id))
	if err != nil {
		return err
	}
	defer it.Close()
	if !it.Valid() {
		return nil
	}
	key, err := it.Key()
	if err != nil {
		return err
	}
	return errorsmod.Wrapf(pledgeway.ErrState, "reservation %s is wanted by the open intent %s", reservation.Id, key.K2())
}
