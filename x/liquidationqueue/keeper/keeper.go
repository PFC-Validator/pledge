// Package keeper implements prefunded discount queues. Bids wait, then share
// what their slot buys in proportion to what they have left. A sale touches
// slots and never bids, so its work does not grow with the number of bidders.
package keeper

import (
	"cosmossdk.io/collections"
	corestore "cosmossdk.io/core/store"
	"github.com/cosmos/cosmos-sdk/codec"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/liquidationqueue/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	"github.com/terra-money/core/v2/x/pledgeway/market"
)

type (
	bidKey   = collections.Pair[string, uint64]
	slotKey  = collections.Pair[string, uint32]
	roundKey = collections.Triple[string, uint32, uint64]
	dueKey   = collections.Triple[int64, string, uint64]
)

// Keeper owns the queues, their bids and their custody.
type Keeper struct {
	authority string
	policy    expected.Policy
	escrow    market.Escrow

	Schema collections.Schema
	Params collections.Item[types.Params]
	Queues collections.Map[string, types.Queue]
	Rounds collections.Map[roundKey, types.Round]
	// Current is each slot's round that still buys, if it has one.
	Current collections.Map[slotKey, uint64]
	Bids    collections.Map[bidKey, types.Bid]
	// OpenBids lists the bids that are not closed, by openBids and ID.
	OpenBids collections.KeySet[bidKey]
	// Due lists the waiting bids by the time they become active.
	Due        collections.KeySet[dueKey]
	Fills      collections.Map[collections.Pair[string, string], types.Fill] // by queue and liquidation
	Operations pledgeway.Operations
}

// NewKeeper wires the keeper.
func NewKeeper(cdc codec.BinaryCodec, store corestore.KVStoreService, bank expected.Bank, policy expected.Policy, authority string) *Keeper {
	sb := collections.NewSchemaBuilder(store)
	str, u64 := collections.StringKey, collections.Uint64Key
	k := &Keeper{
		authority: authority, policy: policy, escrow: market.NewEscrow(bank, types.ModuleName),
		Params:     collections.NewItem(sb, types.ParamsKey, "params", codec.CollValue[types.Params](cdc)),
		Queues:     collections.NewMap(sb, types.QueuesKey, "queues", str, codec.CollValue[types.Queue](cdc)),
		Rounds:     collections.NewMap(sb, types.RoundsKey, "rounds", collections.TripleKeyCodec(str, collections.Uint32Key, u64), codec.CollValue[types.Round](cdc)),
		Current:    collections.NewMap(sb, types.CurrentKey, "current", collections.PairKeyCodec(str, collections.Uint32Key), collections.Uint64Value),
		Bids:       collections.NewMap(sb, types.BidsKey, "bids", collections.PairKeyCodec(str, u64), codec.CollValue[types.Bid](cdc)),
		OpenBids:   collections.NewKeySet(sb, types.OpenBidsKey, "open_bids", collections.PairKeyCodec(str, u64)),
		Due:        collections.NewKeySet(sb, types.DueKey, "due", collections.TripleKeyCodec(collections.Int64Key, str, u64)),
		Fills:      collections.NewMap(sb, types.FillsKey, "fills", collections.PairKeyCodec(str, str), codec.CollValue[types.Fill](cdc)),
		Operations: pledgeway.NewOperations(sb, types.OperationsKey, cdc),
	}
	schema, err := sb.Build()
	if err != nil {
		panic(err)
	}
	k.Schema = schema
	return k
}

// GetQueue returns a queue, or pledgeway.ErrNotFound.
func (k *Keeper) GetQueue(ctx sdk.Context, id string) (types.Queue, error) {
	q, err := k.Queues.Get(ctx, id)
	return q, market.NotFound(err, "queue", id)
}

func (k *Keeper) getBid(ctx sdk.Context, queue string, id uint64) (types.Bid, error) {
	b, err := k.Bids.Get(ctx, collections.Join(queue, id))
	return b, market.NotFound(err, "bid", id)
}

// openBids names one bidder's part of a queue. Neither name has spaces.
func openBids(queue, bidder string) string { return queue + " " + bidder }

// setBid stores a bid with the state that its amounts imply.
func (k *Keeper) setBid(ctx sdk.Context, b types.Bid) error {
	open := collections.Join(openBids(b.Queue, b.Bidder), b.Id)
	change := k.OpenBids.Set
	switch {
	case b.Waiting.IsPositive():
		b.State = types.BidState_BID_STATE_WAITING
	case b.Open():
		b.State = types.BidState_BID_STATE_ACTIVE
	default:
		b.State, change = types.BidState_BID_STATE_CLOSED, k.OpenBids.Remove
	}
	if err := change(ctx, open); err != nil {
		return err
	}
	return k.Bids.Set(ctx, collections.Join(b.Queue, b.Id), b)
}

// current returns the round in which a slot buys.
func (k *Keeper) current(ctx sdk.Context, queue string, slot uint32) (types.Round, bool, error) {
	n, found, err := market.Lookup(ctx, k.Current, collections.Join(queue, slot))
	if err != nil || !found {
		return types.Round{}, false, err
	}
	r, err := k.Rounds.Get(ctx, collections.Join3(queue, slot, n))
	return r, err == nil, err
}

// setRound stores a round, or deletes it after its last bid has left. The
// rounding that is left over then becomes the queue's dust.
func (k *Keeper) setRound(ctx sdk.Context, q *types.Queue, r types.Round) error {
	key, slot := collections.Join3(r.Queue, r.Slot, r.Round), collections.Join(r.Queue, r.Slot)
	if r.Over || r.Shares.IsZero() {
		// The slot may have a new round already.
		if n, found, err := market.Lookup(ctx, k.Current, slot); err != nil {
			return err
		} else if found && n == r.Round {
			if err := k.Current.Remove(ctx, slot); err != nil {
				return err
			}
		}
	}
	if r.Shares.IsPositive() {
		return k.Rounds.Set(ctx, key, r)
	}
	if r.Over {
		q.Residual = q.Residual.Sub(r.Funds)
	} else {
		q.Active = q.Active.Sub(r.Funds)
	}
	q.SettlementDust = q.SettlementDust.Add(r.Funds)
	q.Collateral, q.CollateralDust = q.Collateral.Sub(r.Collateral), q.CollateralDust.Add(r.Collateral)
	return k.Rounds.Remove(ctx, key)
}

// backed checks both assets of a queue against its custody.
func (k *Keeper) backed(ctx sdk.Context, q types.Queue) error {
	if err := k.escrow.Backed(ctx, q.Id, q.Terms.SettlementDenom, q.SettlementOwed()); err != nil {
		return err
	}
	return k.escrow.Backed(ctx, q.Id, q.Terms.CollateralDenom, q.CollateralOwed())
}

func (k *Keeper) emit(ctx sdk.Context, event, queue string, attrs ...sdk.Attribute) {
	ctx.EventManager().EmitEvent(sdk.NewEvent(event,
		sdk.NewAttribute("module_version", types.ModuleVersion),
		sdk.NewAttribute("object_id", queue),
	).AppendAttributes(attrs...))
}

func attr(key, value string) sdk.Attribute { return sdk.NewAttribute(key, value) }
