// Package keeper turns the validators' reports about published wallet lists
// into committed memberships, each with its source and evidence.
package keeper

import (
	"errors"
	"strconv"

	"cosmossdk.io/collections"
	corestore "cosmossdk.io/core/store"
	errorsmod "cosmossdk.io/errors"
	"github.com/cosmos/cosmos-sdk/codec"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/listoracle/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/voteext/observe"
)

const moduleVersion = "1"

// membershipKey is source, wallet, record and the height that accepted the
// change.
type membershipKey = collections.Quad[string, string, string, int64]

// Keeper owns the sources and what they list.
type Keeper struct {
	authority    string
	observations observe.Source
	differences  differences

	Schema      collections.Schema
	Params      collections.Item[types.Params]
	Sources     collections.Map[string, types.Source]
	Memberships collections.Map[membershipKey, types.Membership]
	Indexes     collections.Map[string, types.SourceIndex]
	// Checkpoints is keyed by source and the height that accepted it.
	Checkpoints collections.Map[collections.Pair[string, int64], types.Checkpoint]
	Loads       collections.Map[string, types.Load]
	// Held has the last block that may hide a report of a newer publication,
	// for each source. It has a meaning only in that block, so an export leaves
	// it out.
	Held collections.Map[string, int64]
}

// NewKeeper returns a keeper that abstains until SetObservations is called.
func NewKeeper(cdc codec.BinaryCodec, store corestore.KVStoreService, authority string) *Keeper {
	sb := collections.NewSchemaBuilder(store)
	k := &Keeper{
		authority: authority,
		Params:    collections.NewItem(sb, types.ParamsKey, "params", codec.CollValue[types.Params](cdc)),
		Sources:   collections.NewMap(sb, types.SourcesKey, "sources", collections.StringKey, codec.CollValue[types.Source](cdc)),
		Memberships: collections.NewMap(sb, types.MembershipsKey, "memberships",
			collections.QuadKeyCodec(collections.StringKey, collections.StringKey, collections.StringKey, collections.Int64Key),
			codec.CollValue[types.Membership](cdc)),
		Indexes: collections.NewMap(sb, types.IndexesKey, "indexes", collections.StringKey, codec.CollValue[types.SourceIndex](cdc)),
		Checkpoints: collections.NewMap(sb, types.CheckpointsKey, "checkpoints",
			collections.PairKeyCodec(collections.StringKey, collections.Int64Key), codec.CollValue[types.Checkpoint](cdc)),
		Loads: collections.NewMap(sb, types.LoadsKey, "loads", collections.StringKey, codec.CollValue[types.Load](cdc)),
		Held:  collections.NewMap(sb, types.HeldKey, "held", collections.StringKey, collections.Int64Value),
	}
	schema, err := sb.Build()
	if err != nil {
		panic(err)
	}
	k.Schema = schema
	return k
}

// SetObservations gives a validator its local source. It affects only what
// this validator reports, never what the node accepts.
func (k *Keeper) SetObservations(s observe.Source) { k.observations = s }

func (k *Keeper) source(ctx sdk.Context, id string) (types.Source, error) {
	s, err := k.Sources.Get(ctx, id)
	if errors.Is(err, collections.ErrNotFound) {
		return s, errorsmod.Wrapf(pledgeway.ErrNotFound, "source %.80q", id)
	}
	return s, err
}

func (k *Keeper) sources(ctx sdk.Context) ([]types.Source, error) {
	it, err := k.Sources.Iterate(ctx, nil)
	if err != nil {
		return nil, err
	}
	return it.Values()
}

func (k *Keeper) index(ctx sdk.Context, source string) (types.SourceIndex, error) {
	n, err := k.Indexes.Get(ctx, source)
	if errors.Is(err, collections.ErrNotFound) {
		return types.SourceIndex{Source: source}, nil
	}
	return n, err
}

// load returns the batch that a source is storing, if there is one.
func (k *Keeper) load(ctx sdk.Context, source string) (types.Load, bool, error) {
	l, err := k.Loads.Get(ctx, source)
	if errors.Is(err, collections.ErrNotFound) {
		return l, false, nil
	}
	return l, err == nil, err
}

// checkpoint returns the last confirmation in force after a block, or the mark
// that ended it. The zero checkpoint means that there is none.
func (k *Keeper) checkpoint(ctx sdk.Context, source string, height int64) (types.Checkpoint, error) {
	it, err := k.Checkpoints.Iterate(ctx, collections.NewPrefixedPairRange[string, int64](source).EndInclusive(height).Descending())
	if err != nil {
		return types.Checkpoint{}, err
	}
	defer it.Close()
	if !it.Valid() {
		return types.Checkpoint{}, nil
	}
	return it.Value()
}

// coverage tells how far a source answers for a network after a block. A past
// height is judged by the source's current configuration and without its time,
// which is not known.
func (k *Keeper) coverage(ctx sdk.Context, s types.Source, network string, height int64) (types.Coverage, error) {
	if !s.Covers(network) {
		return types.Coverage_COVERAGE_UNSUPPORTED, nil
	}
	now := int64(0)
	if height == ctx.BlockHeight() {
		now = ctx.BlockTime().Unix()
	}
	c, err := k.checkpoint(ctx, s.Id, height)
	switch {
	case err != nil:
		return types.Coverage_COVERAGE_UNSPECIFIED, err
	case c.Version != s.Version || c.Updating || !s.ActiveAt(height):
		return types.Coverage_COVERAGE_PARTIAL, nil
	case !c.FreshAt(s, height, now):
		return types.Coverage_COVERAGE_STALE, nil
	}
	held, err := k.Held.Get(ctx, s.Id)
	switch {
	case err != nil && !errors.Is(err, collections.ErrNotFound):
		return types.Coverage_COVERAGE_UNSPECIFIED, err
	case err == nil && held == height:
		return types.Coverage_COVERAGE_STALE, nil
	}
	return types.Coverage_COVERAGE_COMPLETE, nil
}

// matches returns the records of a source that list a wallet after a block.
func (k *Keeper) matches(ctx sdk.Context, source, network string, address []byte, height int64) ([]types.Membership, error) {
	var out []types.Membership
	err := k.walkCurrent(ctx, collections.NewSuperPrefixedQuadRange[string, string, string, int64](source, types.WalletKey(network, address)), height,
		func(m types.Membership) {
			if m.Listed {
				out = append(out, m)
			}
		})
	return out, err
}

// walkCurrent visits the state of every membership in the range as it was
// after a block. A membership's changes are next to each other, oldest first.
func (k *Keeper) walkCurrent(ctx sdk.Context, r collections.Ranger[membershipKey], height int64, visit func(types.Membership)) error {
	var last *types.Membership
	err := k.Memberships.Walk(ctx, r, func(key membershipKey, m types.Membership) (bool, error) {
		if key.K4() > height {
			return false, nil
		}
		if last != nil && (last.Record != m.Record || types.WalletKey(last.Network, last.Address) != key.K2()) {
			visit(*last)
		}
		last = &m
		return false, nil
	})
	if err == nil && last != nil {
		visit(*last)
	}
	return err
}

func newEvent(name, object string, attributes ...sdk.Attribute) sdk.Event {
	return sdk.NewEvent(name, append([]sdk.Attribute{
		sdk.NewAttribute("module_version", moduleVersion),
		sdk.NewAttribute("object_id", object),
	}, attributes...)...)
}

func number[N int64 | uint64](name string, n N) sdk.Attribute {
	if n < 0 {
		return sdk.NewAttribute(name, strconv.FormatInt(int64(n), 10))
	}
	return sdk.NewAttribute(name, strconv.FormatUint(uint64(n), 10))
}
