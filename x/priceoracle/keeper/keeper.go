// Package keeper turns the validators' price reports into committed prices.
package keeper

import (
	"errors"
	"strconv"
	"sync"

	"cosmossdk.io/collections"
	corestore "cosmossdk.io/core/store"
	errorsmod "cosmossdk.io/errors"
	"github.com/cosmos/cosmos-sdk/codec"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/priceoracle/types"
	"github.com/terra-money/core/v2/x/voteext/observe"
)

const moduleVersion = "1"

// Keeper owns the feeds and their prices.
type Keeper struct {
	cdc          codec.BinaryCodec
	authority    string
	observations observe.Source
	// reported has the youngest observation that this validator reported for
	// each feed. It is this node's own memory and no part of the state.
	reported sync.Map

	Schema collections.Schema
	Params collections.Item[types.Params]
	Feeds  collections.Map[string, types.Feed]
	// Prices is keyed by feed and the height that accepted the price.
	Prices collections.Map[collections.Pair[string, int64], types.Price]
	// Held has the last block that may hide a newer price, for each feed. The
	// price does not count in that block, nor does the price of that block later.
	Held collections.Map[string, int64]
	// Wide has the proposers whose last block left out votes that could have
	// moved the price far, for each feed. An export leaves it out, because the
	// next blocks tell it again.
	Wide collections.KeySet[collections.Pair[string, []byte]]
}

// NewKeeper returns a keeper that abstains until SetObservations is called.
func NewKeeper(cdc codec.BinaryCodec, store corestore.KVStoreService, authority string) *Keeper {
	sb := collections.NewSchemaBuilder(store)
	k := &Keeper{
		cdc:       cdc,
		authority: authority,
		Params:    collections.NewItem(sb, types.ParamsKey, "params", codec.CollValue[types.Params](cdc)),
		Feeds:     collections.NewMap(sb, types.FeedsKey, "feeds", collections.StringKey, codec.CollValue[types.Feed](cdc)),
		Prices: collections.NewMap(sb, types.PricesKey, "prices",
			collections.PairKeyCodec(collections.StringKey, collections.Int64Key), codec.CollValue[types.Price](cdc)),
		Held: collections.NewMap(sb, types.HeldKey, "held", collections.StringKey, collections.Int64Value),
		Wide: collections.NewKeySet(sb, types.WideKey, "wide", collections.PairKeyCodec(collections.StringKey, collections.BytesKey)),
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
func (k *Keeper) SetObservations(s observe.Source) {
	k.observations = s
	k.reported.Clear()
}

type reported struct {
	version    uint64
	observedAt int64
}

// wentBack reports whether this validator already reported a younger
// observation. A reader that restarts can still hold what it read before.
func (k *Keeper) wentBack(r types.Report) bool {
	last, ok := k.reported.Load(r.Feed)
	if ok && last.(reported).version == r.Version && r.ObservedAt < last.(reported).observedAt {
		return true
	}
	k.reported.Store(r.Feed, reported{r.Version, r.ObservedAt})
	return false
}

func (k *Keeper) feed(ctx sdk.Context, id string) (types.Feed, error) {
	f, err := k.Feeds.Get(ctx, id)
	if errors.Is(err, collections.ErrNotFound) {
		return f, errorsmod.Wrapf(pledgeway.ErrNotFound, "feed %.80q", id)
	}
	return f, err
}

func (k *Keeper) feeds(ctx sdk.Context) ([]types.Feed, error) {
	it, err := k.Feeds.Iterate(ctx, nil)
	if err != nil {
		return nil, err
	}
	return it.Values()
}

// Price returns the latest price and whether it may be used. A caller must
// decide what it does with any other state than PRICE_STATE_FRESH, and with a
// price that is simulated or shadow.
func (k *Keeper) Price(ctx sdk.Context, feed string) (types.Price, types.PriceState, error) {
	return k.priceAt(ctx, feed, ctx.BlockHeight(), ctx.BlockTime().Unix())
}

func (k *Keeper) priceAt(ctx sdk.Context, id string, height, blockTime int64) (types.Price, types.PriceState, error) {
	none := types.PriceState_PRICE_STATE_UNINITIALIZED
	feed, err := k.feed(ctx, id)
	if err != nil {
		return types.Price{}, none, err
	}
	price, found, err := k.lastPrice(ctx, id, height)
	if err != nil || !found {
		return types.Price{}, none, err
	}
	if blockTime == 0 {
		// A past height is judged by the version it had.
		feed.Version = price.Version
	}
	state := feed.StateAt(price, height, blockTime)
	if state == none {
		price = types.Price{}
	}
	if state == types.PriceState_PRICE_STATE_FRESH {
		held, err := k.held(ctx, id)
		if err != nil {
			return types.Price{}, none, err
		}
		// A price that did not count in its own block does not count later.
		if held == height || held == price.AppliedHeight {
			state = types.PriceState_PRICE_STATE_STALE
		}
	}
	return price, state, nil
}

// held returns the last block that a feed's price did not count in, or zero.
func (k *Keeper) held(ctx sdk.Context, feed string) (int64, error) {
	height, err := k.Held.Get(ctx, feed)
	if errors.Is(err, collections.ErrNotFound) {
		return 0, nil
	}
	return height, err
}

// lastPrice returns the price in force after a block.
func (k *Keeper) lastPrice(ctx sdk.Context, feed string, height int64) (types.Price, bool, error) {
	it, err := k.Prices.Iterate(ctx, collections.NewPrefixedPairRange[string, int64](feed).EndInclusive(height).Descending())
	if err != nil {
		return types.Price{}, false, err
	}
	defer it.Close()
	if !it.Valid() {
		return types.Price{}, false, nil
	}
	p, err := it.Value()
	return p, err == nil, err
}

// record stores a price and removes at most two that are past the retention.
func (k *Keeper) record(ctx sdk.Context, p types.Price) error {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	var old []collections.Pair[string, int64]
	err = k.Prices.Walk(ctx, collections.NewPrefixedPairRange[string, int64](p.Feed).EndExclusive(p.AppliedHeight-int64(params.HistoryBlocks)),
		func(key collections.Pair[string, int64], _ types.Price) (bool, error) {
			old = append(old, key)
			return len(old) == 2, nil
		})
	if err != nil {
		return err
	}
	for _, key := range old {
		if err := k.Prices.Remove(ctx, key); err != nil {
			return err
		}
	}
	return k.Prices.Set(ctx, collections.Join(p.Feed, p.AppliedHeight), p)
}

func newEvent(name, object string, attributes ...sdk.Attribute) sdk.Event {
	return sdk.NewEvent(name, append([]sdk.Attribute{
		sdk.NewAttribute("module_version", moduleVersion),
		sdk.NewAttribute("object_id", object),
	}, attributes...)...)
}

func number(name string, n int64) sdk.Attribute {
	return sdk.NewAttribute(name, strconv.FormatInt(n, 10))
}
