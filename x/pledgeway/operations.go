package pledgeway

import (
	"bytes"
	"errors"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	"github.com/cosmos/cosmos-sdk/codec"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/gogoproto/proto"
)

// MaxOperationIDLength bounds an operation ID.
const MaxOperationIDLength = 64

// Operations keeps one record for each signer and operation ID, for ever.
type Operations struct {
	Map collections.Map[collections.Pair[string, string], OperationRecord]
}

// NewOperations adds the table to a module's schema.
func NewOperations(sb *collections.SchemaBuilder, prefix collections.Prefix, cdc codec.BinaryCodec) Operations {
	return Operations{collections.NewMap(sb, prefix, "operations",
		collections.PairKeyCodec(collections.StringKey, collections.StringKey), codec.CollValue[OperationRecord](cdc))}
}

// Once runs do the first time a signer sends an operation ID. An exact retry
// gets the stored response and runs nothing. A different request under the
// same ID fails with ErrConflict. request is the whole message.
func (o Operations) Once(ctx sdk.Context, signer, operationID string, request Marshaler, response interface {
	Marshaler
	Unmarshal([]byte) error
}, do func() error) error {
	if err := ValidateID(operationID, MaxOperationIDLength); err != nil {
		return err
	}
	body, err := SigningBytes(proto.MessageName(request), request)
	if err != nil {
		return err
	}
	digest, key := hash(body), collections.Join(signer, operationID)
	old, err := o.Map.Get(ctx, key)
	switch {
	case err == nil:
		if !bytes.Equal(old.Digest, digest) {
			return errorsmod.Wrapf(ErrConflict, "operation %s", operationID)
		}
		return response.Unmarshal(old.Response)
	case !errors.Is(err, collections.ErrNotFound):
		return err
	}
	if err := do(); err != nil {
		return err
	}
	out, err := response.Marshal()
	if err != nil {
		return err
	}
	return o.Map.Set(ctx, key, OperationRecord{Signer: signer, OperationId: operationID, Digest: digest, Response: out, Height: ctx.BlockHeight()})
}

// Export returns every record in key order.
func (o Operations) Export(ctx sdk.Context) ([]OperationRecord, error) {
	it, err := o.Map.Iterate(ctx, nil)
	if err != nil {
		return nil, err
	}
	return it.Values()
}

// Import restores exported records and refuses a repeated key.
func (o Operations) Import(ctx sdk.Context, records []OperationRecord) error {
	for _, r := range records {
		key := collections.Join(r.Signer, r.OperationId)
		if has, err := o.Map.Has(ctx, key); err != nil {
			return err
		} else if has {
			return errorsmod.Wrapf(ErrConflict, "operation %s appears twice in genesis", r.OperationId)
		}
		if err := o.Map.Set(ctx, key, r); err != nil {
			return err
		}
	}
	return nil
}
