// Package keeper records which facts a registered issuer signed, and answers
// whether a fact may be relied on at a height.
package keeper

import (
	"errors"

	"cosmossdk.io/collections"
	corestore "cosmossdk.io/core/store"
	errorsmod "cosmossdk.io/errors"
	"github.com/cosmos/cosmos-sdk/codec"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/attestation/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

type (
	// keyRef is an issuer and one of its key IDs.
	keyRef = collections.Pair[string, string]
	// position orders records by accepted height, then ID.
	position = collections.Pair[int64, string]
)

// Keeper owns the module state.
type Keeper struct {
	policy    expected.Policy
	hooks     expected.AttestationHooks
	authority string

	Schema  collections.Schema
	Params  collections.Item[types.Params]
	Issuers collections.Map[string, types.Issuer]
	Keys    collections.Map[keyRef, types.IssuerKey]
	// PublicKeys finds the ID an issuer already gave to a public key.
	PublicKeys   collections.Map[collections.Pair[string, []byte], string]
	Attestations collections.Map[string, types.Attestation]
	// Sources holds the current record for an issuer, schema family and
	// source record ID.
	Sources collections.Map[collections.Triple[string, string, string], string]
	// Subjects lists records by audience and subject.
	Subjects collections.KeySet[collections.Pair[collections.Pair[string, string], position]]
	// Signed lists records by the key that signed them.
	Signed    collections.KeySet[collections.Pair[keyRef, position]]
	KeySweeps collections.Map[keyRef, types.KeySweep]
	// Expiries are the times at which statements expire. ExpiryMarks maps
	// the time of a block in which one passed to the block's height.
	Expiries    collections.KeySet[int64]
	ExpiryMarks collections.Map[int64, int64]
}

var _ expected.Attestation = (*Keeper)(nil)

// NewKeeper wires the keeper. authority is the account that sets parameters.
func NewKeeper(cdc codec.BinaryCodec, store corestore.KVStoreService, policy expected.Policy, authority string) *Keeper {
	if _, err := pledgeway.Address("authority", authority); err != nil {
		panic(err)
	}
	sb := collections.NewSchemaBuilder(store)
	refs := collections.PairKeyCodec(collections.StringKey, collections.StringKey)
	positions := collections.PairKeyCodec(collections.Int64Key, collections.StringKey)
	k := &Keeper{
		policy: policy, authority: authority,
		Params:       collections.NewItem(sb, types.ParamsKey, "params", codec.CollValue[types.Params](cdc)),
		Issuers:      collections.NewMap(sb, types.IssuersKey, "issuers", collections.StringKey, codec.CollValue[types.Issuer](cdc)),
		Keys:         collections.NewMap(sb, types.KeysKey, "keys", refs, codec.CollValue[types.IssuerKey](cdc)),
		PublicKeys:   collections.NewMap(sb, types.PublicKeysKey, "public_keys", collections.PairKeyCodec(collections.StringKey, collections.BytesKey), collections.StringValue),
		Attestations: collections.NewMap(sb, types.AttestationsKey, "attestations", collections.StringKey, codec.CollValue[types.Attestation](cdc)),
		Sources:      collections.NewMap(sb, types.SourcesKey, "sources", collections.TripleKeyCodec(collections.StringKey, collections.StringKey, collections.StringKey), collections.StringValue),
		Subjects:     collections.NewKeySet(sb, types.SubjectsKey, "subjects", collections.PairKeyCodec(refs, positions)),
		Signed:       collections.NewKeySet(sb, types.SignedKey, "signed", collections.PairKeyCodec(refs, positions)),
		KeySweeps:    collections.NewMap(sb, types.KeySweepsKey, "key_sweeps", refs, codec.CollValue[types.KeySweep](cdc)),
		Expiries:     collections.NewKeySet(sb, types.ExpiriesKey, "expiries", collections.Int64Key),
		ExpiryMarks:  collections.NewMap(sb, types.ExpiryMarksKey, "expiry_marks", collections.Int64Key, collections.Int64Value),
	}
	schema, err := sb.Build()
	if err != nil {
		panic(err)
	}
	k.Schema = schema
	return k
}

// SetHooks connects the consumers. It may be called once.
func (k *Keeper) SetHooks(h expected.AttestationHooks) {
	if k.hooks != nil {
		panic("attestation hooks were already set")
	}
	k.hooks = h
}

// find reads one value and names what is missing.
func find[K, V any](ctx sdk.Context, m collections.Map[K, V], key K, what, name string) (V, error) {
	v, err := m.Get(ctx, key)
	if errors.Is(err, collections.ErrNotFound) {
		return v, errorsmod.Wrapf(pledgeway.ErrNotFound, "%s %.200q", what, name)
	}
	return v, err
}

// GetIssuer returns the issuer, or pledgeway.ErrNotFound.
func (k *Keeper) GetIssuer(ctx sdk.Context, id string) (types.Issuer, error) {
	return find(ctx, k.Issuers, id, "issuer", id)
}

// GetKey returns a current or past key of the issuer, or
// pledgeway.ErrNotFound.
func (k *Keeper) GetKey(ctx sdk.Context, issuer, id string) (types.IssuerKey, error) {
	return find(ctx, k.Keys, collections.Join(issuer, id), "key", id)
}

// GetAttestation returns the record, or pledgeway.ErrNotFound.
func (k *Keeper) GetAttestation(ctx sdk.Context, id string) (types.Attestation, error) {
	return find(ctx, k.Attestations, id, "attestation", id)
}

func event(name, objectID string, attributes ...sdk.Attribute) sdk.Event {
	return sdk.NewEvent(name, append([]sdk.Attribute{
		sdk.NewAttribute(types.AttributeModuleVersion, types.ModuleVersion),
		sdk.NewAttribute(types.AttributeObjectID, objectID),
	}, attributes...)...)
}
