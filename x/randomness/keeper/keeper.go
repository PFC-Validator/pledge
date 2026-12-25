// Package keeper commits draws, collects the committee's signature shares and
// publishes one beacon output for each round.
package keeper

import (
	"errors"
	"fmt"
	"strconv"

	"cosmossdk.io/collections"
	corestore "cosmossdk.io/core/store"
	errorsmod "cosmossdk.io/errors"
	"github.com/cosmos/cosmos-sdk/codec"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/randomness/types"
)

const moduleVersion = "1"

// Signer holds this validator's own secret shares. beacon.Keys is the local
// implementation, and a remote signer could be another.
type Signer interface {
	// Index returns the holder's index in a key, or false without a share.
	Index(epoch uint64, keyID []byte) (uint32, bool)
	// Sign must not wait for anything: it runs while CometBFT votes.
	Sign(epoch uint64, message []byte) ([]byte, error)
}

type roundID = collections.Pair[uint64, uint64]

// Keeper owns the epochs, rounds and draws.
type Keeper struct {
	policy      types.Policy
	obligations types.Obligations
	authority   string
	signer      Signer

	Schema collections.Schema
	Params collections.Item[types.Params]
	Epochs collections.Map[uint64, types.Epoch]
	// Rounds is keyed by epoch and round.
	Rounds collections.Map[roundID, types.Round]
	// Pending indexes the rounds without a result, oldest first.
	Pending collections.KeySet[roundID]
	// Shares holds the verified shares of pending rounds by epoch, round and
	// index.
	Shares collections.Map[collections.Triple[uint64, uint64, uint32], []byte]
	Draws  collections.Map[string, types.Draw]
	Audits collections.Map[string, types.Population]
	// Months holds the first height of each month.
	Months collections.Map[string, int64]
}

// NewKeeper returns a keeper whose validator abstains until SetSigner is
// called.
func NewKeeper(cdc codec.BinaryCodec, store corestore.KVStoreService, policy types.Policy, obligations types.Obligations, authority string) *Keeper {
	sb := collections.NewSchemaBuilder(store)
	pair := collections.PairKeyCodec(collections.Uint64Key, collections.Uint64Key)
	k := &Keeper{
		policy: policy, obligations: obligations, authority: authority,
		Params:  collections.NewItem(sb, types.ParamsKey, "params", codec.CollValue[types.Params](cdc)),
		Epochs:  collections.NewMap(sb, types.EpochsKey, "epochs", collections.Uint64Key, codec.CollValue[types.Epoch](cdc)),
		Rounds:  collections.NewMap(sb, types.RoundsKey, "rounds", pair, codec.CollValue[types.Round](cdc)),
		Pending: collections.NewKeySet(sb, types.PendingKey, "pending", pair),
		Shares: collections.NewMap(sb, types.SharesKey, "shares",
			collections.TripleKeyCodec(collections.Uint64Key, collections.Uint64Key, collections.Uint32Key), collections.BytesValue),
		Draws:  collections.NewMap(sb, types.DrawsKey, "draws", collections.StringKey, codec.CollValue[types.Draw](cdc)),
		Audits: collections.NewMap(sb, types.AuditsKey, "audits", collections.StringKey, codec.CollValue[types.Population](cdc)),
		Months: collections.NewMap(sb, types.MonthsKey, "months", collections.StringKey, collections.Int64Value),
	}
	schema, err := sb.Build()
	if err != nil {
		panic(err)
	}
	k.Schema = schema
	return k
}

// SetSigner gives a validator its secret shares. It affects only what this
// validator contributes, never what the node accepts.
func (k *Keeper) SetSigner(s Signer) { k.signer = s }

func missing(err error, format string, args ...any) error {
	if errors.Is(err, collections.ErrNotFound) {
		return errorsmod.Wrapf(pledgeway.ErrNotFound, format, args...)
	}
	return err
}

func (k *Keeper) epoch(ctx sdk.Context, number uint64) (types.Epoch, error) {
	e, err := k.Epochs.Get(ctx, number)
	return e, missing(err, "epoch %d", number)
}

func (k *Keeper) round(ctx sdk.Context, epoch, number uint64) (types.Round, error) {
	r, err := k.Rounds.Get(ctx, collections.Join(epoch, number))
	return r, missing(err, "round %d/%d", epoch, number)
}

func (k *Keeper) draw(ctx sdk.Context, id string) (types.Draw, error) {
	d, err := k.Draws.Get(ctx, id)
	return d, missing(err, "draw %.80q", id)
}

// lastEpoch returns the epoch with the highest number that keep accepts.
func (k *Keeper) lastEpoch(ctx sdk.Context, keep func(types.Epoch) bool) (types.Epoch, bool, error) {
	var (
		last  types.Epoch
		found bool
	)
	err := k.Epochs.Walk(ctx, new(collections.Range[uint64]).Descending(), func(_ uint64, e types.Epoch) (bool, error) {
		if found = keep(e); found {
			last = e
		}
		return found, nil
	})
	return last, found, err
}

// received returns the indices whose shares a round has, in ascending order.
func (k *Keeper) received(ctx sdk.Context, r types.Round) ([]uint32, error) {
	var out []uint32
	err := k.Shares.Walk(ctx, collections.NewSuperPrefixedTripleRange[uint64, uint64, uint32](r.Epoch, r.Number),
		func(key collections.Triple[uint64, uint64, uint32], _ []byte) (bool, error) {
			out = append(out, key.K3())
			return false, nil
		})
	return out, err
}

// resolve ends a pending round and removes its shares.
func (k *Keeper) resolve(ctx sdk.Context, r types.Round) error {
	r.ResolvedHeight = ctx.BlockHeight()
	id := collections.Join(r.Epoch, r.Number)
	if err := k.Rounds.Set(ctx, id, r); err != nil {
		return err
	}
	if err := k.Pending.Remove(ctx, id); err != nil {
		return err
	}
	return k.Shares.Clear(ctx, collections.NewSuperPrefixedTripleRange[uint64, uint64, uint32](r.Epoch, r.Number))
}

func newEvent(name, object string, attributes ...sdk.Attribute) sdk.Event {
	return sdk.NewEvent(name, append([]sdk.Attribute{
		sdk.NewAttribute("module_version", moduleVersion),
		sdk.NewAttribute("object_id", object),
	}, attributes...)...)
}

func roundName(epoch, number uint64) string { return fmt.Sprintf("%d/%d", epoch, number) }

func number(name string, n int64) sdk.Attribute {
	return sdk.NewAttribute(name, strconv.FormatInt(n, 10))
}
