package market

import (
	"context"
	"errors"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/query"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/terra-money/core/v2/x/pledgeway"
)

// Atomic runs do in a cached context and keeps its writes and events only
// when it succeeds.
func Atomic(ctx sdk.Context, do func(sdk.Context) error) error {
	cached, write := ctx.CacheContext()
	if err := do(cached); err != nil {
		return err
	}
	write()
	return nil
}

// NotFound turns a missing entry into the shared error.
func NotFound(err error, kind string, id any) error {
	if errors.Is(err, collections.ErrNotFound) {
		return errorsmod.Wrapf(pledgeway.ErrNotFound, "%s %.260v", kind, id)
	}
	return err
}

// Lookup reports whether an entry exists instead of failing without it.
func Lookup[K, V any](ctx context.Context, table collections.Map[K, V], key K) (V, bool, error) {
	v, err := table.Get(ctx, key)
	if errors.Is(err, collections.ErrNotFound) {
		return v, false, nil
	}
	return v, err == nil, err
}

// Values lists a table in key order.
func Values[K, V any](ctx context.Context, table collections.Map[K, V]) ([]V, error) {
	it, err := table.Iterate(ctx, nil)
	if err != nil {
		return nil, err
	}
	return it.Values()
}

// Import fills a table and refuses a repeated key.
func Import[K, V any](ctx context.Context, table collections.Map[K, V], values []V, key func(V) K) error {
	for _, v := range values {
		k := key(v)
		if has, err := table.Has(ctx, k); err != nil {
			return err
		} else if has {
			return errorsmod.Wrapf(pledgeway.ErrConflict, "%s %v appears twice in genesis", table.GetName(), k)
		}
		if err := table.Set(ctx, k, v); err != nil {
			return err
		}
	}
	return nil
}

// Keys reads at most limit keys of a set, so that the caller can change it.
func Keys[K any](ctx context.Context, set collections.KeySet[K], r collections.Ranger[K], limit int) ([]K, error) {
	it, err := set.Iterate(ctx, r)
	if err != nil {
		return nil, err
	}
	defer it.Close()
	var out []K
	for ; it.Valid() && len(out) < limit; it.Next() {
		k, err := it.Key()
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, nil
}

// ErrEmptyRequest answers a query without a request.
var ErrEmptyRequest = status.Error(codes.InvalidArgument, "empty request")

// Answer gives an error the status that a client expects.
func Answer[R any](res *R, err error) (*R, error) {
	if errors.Is(err, pledgeway.ErrNotFound) || errors.Is(err, collections.ErrNotFound) {
		return nil, status.Error(codes.NotFound, err.Error())
	}
	if err != nil {
		return nil, err
	}
	return res, nil
}

// Page limits a page and drops the total, which would read every record.
func Page(asked *query.PageRequest, limit uint32) *query.PageRequest {
	p := query.PageRequest{}
	if asked != nil {
		p = *asked
	}
	p.CountTotal = false
	if p.Limit == 0 || p.Limit > uint64(limit) {
		p.Limit = uint64(limit)
	}
	return &p
}

// All is the transform of a paged query that returns records as they are.
func All[K, V any](_ K, v V) (V, error) { return v, nil }
