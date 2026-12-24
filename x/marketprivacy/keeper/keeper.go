// Package keeper runs sealed batches. Orders are committed as hashes, opened
// once no more can be added, and then matched by x/marketexecution like any
// others. Whatever is not revealed in time only leaves its hash behind: it
// holds no funds, and no step of a round waits for it.
package keeper

import (
	"strconv"

	"cosmossdk.io/collections"
	corestore "cosmossdk.io/core/store"
	errorsmod "cosmossdk.io/errors"
	"github.com/cosmos/cosmos-sdk/codec"
	sdk "github.com/cosmos/cosmos-sdk/types"

	intents "github.com/terra-money/core/v2/x/intents/types"
	marketexecutionkeeper "github.com/terra-money/core/v2/x/marketexecution/keeper"
	marketexecution "github.com/terra-money/core/v2/x/marketexecution/types"
	"github.com/terra-money/core/v2/x/marketprivacy/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	"github.com/terra-money/core/v2/x/pledgeway/market"
	policy "github.com/terra-money/core/v2/x/policy/types"
)

// Intents is the part of x/intents that puts revealed orders in the book and
// takes them out after the round.
type Intents interface {
	GetIntent(ctx sdk.Context, id string) (intents.Intent, error)
	GetType(ctx sdk.Context, name string, version uint32) (intents.IntentType, error)
	Submit(ctx sdk.Context, msg *intents.MsgSubmitIntent) (id string, existing bool, err error)
	Expire(ctx sdk.Context, id string) error
}

// Execution is the part of x/marketexecution that settles a round.
type Execution interface {
	Market(ctx sdk.Context, id string) (marketexecution.Market, error)
	// MaxBatchOrders is how many orders of one side a batch takes.
	MaxBatchOrders(ctx sdk.Context) (uint32, error)
	// SearchPrice does one step of the search for the one price at which the
	// orders up to a sequence trade. It takes the money of every order that has
	// a say in it. Zero, once it is done, means that nothing trades.
	SearchPrice(ctx sdk.Context, executor, market string, newest uint64, s *marketexecution.PriceSearch) (price uint64, done bool, err error)
	// SettleAt settles the next batch at that price.
	SettleAt(ctx sdk.Context, executor, market string, newest, price uint64) (marketexecutionkeeper.Settlement, error)
	// EndCollected gives back what is left of the money of an order that paid.
	EndCollected(ctx sdk.Context, id string) error
}

// ExecutionOf adapts the keeper of x/marketexecution.
func ExecutionOf(k *marketexecutionkeeper.Keeper) Execution { return execution{k} }

type execution struct{ *marketexecutionkeeper.Keeper }

func (e execution) Market(ctx sdk.Context, id string) (marketexecution.Market, error) {
	m, err := e.Markets.Get(ctx, id)
	return m, market.NotFound(err, "market", id)
}

func (e execution) MaxBatchOrders(ctx sdk.Context) (uint32, error) {
	p, err := e.Params.Get(ctx)
	return p.MaxBatchOrders, err
}

type (
	// roundKey is a market and a round's number.
	roundKey = collections.Pair[string, uint64]
	// entryKey is a round and a commitment's sequence.
	entryKey = collections.Pair[roundKey, uint64]
	// hashKey is a round, and a committer with its commitment.
	hashKey = collections.Pair[roundKey, collections.Pair[string, []byte]]
	// waitingKey is a round, a side, and a rank by price with a sequence.
	waitingKey = collections.Triple[roundKey, int32, collections.Pair[uint64, uint64]]
	// bookKey is a market, a round's number and a sequence.
	bookKey = collections.Triple[string, uint64, uint64]
)

// Keeper owns the venues and the sealed and revealed orders of their rounds.
type Keeper struct {
	authority string
	intents   Intents
	execution Execution

	Schema      collections.Schema
	Params      collections.Item[types.Params]
	Venues      collections.Map[string, types.Venue]
	Rounds      collections.Map[roundKey, types.Round]
	Commitments collections.Map[entryKey, types.Commitment]
	// ByHash finds a commitment's sequence.
	ByHash  collections.Map[hashKey, uint64]
	Reveals collections.Map[entryKey, types.Reveal]
	// ByIntent keeps an intent from being revealed twice.
	ByIntent collections.KeySet[string]
	// Waiting sorts the revealed orders that are not in the book yet.
	Waiting collections.KeySet[waitingKey]
	// InBook lists the orders to take out of the book when their round is over.
	InBook collections.KeySet[bookKey]
}

// NewKeeper wires the keeper. It works after SetExecution.
func NewKeeper(cdc codec.BinaryCodec, store corestore.KVStoreService, intents Intents, authority string) *Keeper {
	sb := collections.NewSchemaBuilder(store)
	round := collections.PairKeyCodec(collections.StringKey, collections.Uint64Key)
	entry := collections.PairKeyCodec(round, collections.Uint64Key)
	k := &Keeper{
		authority: authority, intents: intents,
		Params:      collections.NewItem(sb, types.ParamsKey, "params", codec.CollValue[types.Params](cdc)),
		Venues:      collections.NewMap(sb, types.VenuesKey, "venues", collections.StringKey, codec.CollValue[types.Venue](cdc)),
		Rounds:      collections.NewMap(sb, types.RoundsKey, "rounds", round, codec.CollValue[types.Round](cdc)),
		Commitments: collections.NewMap(sb, types.CommitmentsKey, "commitments", entry, codec.CollValue[types.Commitment](cdc)),
		ByHash: collections.NewMap(sb, types.CommitmentsHashKey, "commitments_by_hash",
			collections.PairKeyCodec(round, collections.PairKeyCodec(collections.StringKey, collections.BytesKey)), collections.Uint64Value),
		Reveals:  collections.NewMap(sb, types.RevealsKey, "reveals", entry, codec.CollValue[types.Reveal](cdc)),
		ByIntent: collections.NewKeySet(sb, types.RevealsIntentKey, "reveals_by_intent", collections.StringKey),
		Waiting: collections.NewKeySet(sb, types.WaitingKey, "waiting",
			collections.TripleKeyCodec(round, collections.Int32Key, collections.PairKeyCodec(collections.Uint64Key, collections.Uint64Key))),
		InBook: collections.NewKeySet(sb, types.InBookKey, "in_book",
			collections.TripleKeyCodec(collections.StringKey, collections.Uint64Key, collections.Uint64Key)),
	}
	schema, err := sb.Build()
	if err != nil {
		panic(err)
	}
	k.Schema = schema
	return k
}

// SetExecution gives the keeper the markets. They need this keeper's guards
// first, so they cannot come with NewKeeper.
func (k *Keeper) SetExecution(e Execution) { k.execution = e }

// opening marks the context in which this module puts an order in a sealed
// market's book, or settles it. Its value is the market.
type opening struct{}

func mark(ctx sdk.Context, market string) sdk.Context { return ctx.WithValue(opening{}, market) }

// refuse stops what would go around the sealed rounds of a market.
func (k *Keeper) refuse(ctx sdk.Context, market string) error {
	if ctx.Value(opening{}) == market {
		return nil
	}
	sealed, err := k.Venues.Has(ctx, market)
	if err == nil && sealed {
		err = pledgeway.Terminal(errorsmod.Wrapf(pledgeway.ErrNotAllowed, "market %s takes and settles only sealed orders", market))
	}
	return err
}

// Guard wraps the handler of orders, so that nobody can put an order in a
// sealed market's book in the open. Other markets do not notice it.
func (k *Keeper) Guard(h expected.IntentHandler) expected.IntentHandler { return guard{h, k} }

type guard struct {
	expected.IntentHandler
	k *Keeper
}

func (g guard) Open(ctx sdk.Context, i intents.Intent) error {
	order, err := marketexecution.DecodeOrder(i.Doc)
	if err != nil {
		return err
	}
	if err := g.k.refuse(ctx, order.Market); err != nil {
		return err
	}
	return g.IntentHandler.Open(ctx, i)
}

// Closed keeps an order from being cancelled while its round is settled, so that
// nobody waits for what the search shows before deciding. Nobody else depends on
// that: an order that has not paid yet has no say in the price, and one that has
// cannot be cancelled anyway. The lock ends with the settlement, at the latest
// with the round.
func (g guard) Closed(ctx sdk.Context, i intents.Intent) error {
	if i.State == intents.IntentState_INTENT_STATE_CANCELLED {
		if err := g.k.checkUnlocked(ctx, i); err != nil {
			return err
		}
	}
	return g.IntentHandler.Closed(ctx, i)
}

func (k *Keeper) checkUnlocked(ctx sdk.Context, i intents.Intent) error {
	order, err := marketexecution.DecodeOrder(i.Doc)
	if err != nil || ctx.Value(opening{}) == order.Market {
		return err
	}
	v, sealed, err := market.Lookup(ctx, k.Venues, order.Market)
	if err != nil || !sealed {
		return err
	}
	now, started := v.Current(ctx.BlockHeight())
	if !started || now.Phase != types.Phase_PHASE_SETTLE || i.Doc.Deadline.Height != now.EndHeight {
		return nil
	}
	r, found, err := market.Lookup(ctx, k.Rounds, collections.Join(v.Market, now.Round))
	if err == nil && found && r.Batch == 0 && (r.Search != nil || r.Price > 0) {
		err = errorsmod.Wrapf(pledgeway.ErrHeld, "round %s is being settled, and its orders cannot be cancelled before height %d", roundName(r), now.EndHeight)
	}
	return err
}

// GuardPolicy wraps the policy that x/marketexecution asks before each batch,
// so that nobody can settle a sealed market while its round is still being
// loaded.
func (k *Keeper) GuardPolicy(p expected.Policy) expected.Policy { return guardedPolicy{p, k} }

type guardedPolicy struct {
	expected.Policy
	k *Keeper
}

func (p guardedPolicy) Authorize(ctx sdk.Context, a policy.Action) (policy.Decision, error) {
	if a.Action == expected.ActionMarketSettle {
		if err := p.k.refuse(ctx, a.Scope); err != nil {
			return policy.Decision{}, err
		}
	}
	return p.Policy.Authorize(ctx, a)
}

func attribute(key, value string) sdk.Attribute { return sdk.NewAttribute(key, value) }

func number(i uint64) string { return strconv.FormatUint(i, 10) }

func emit(ctx sdk.Context, event, object string, attributes ...sdk.Attribute) {
	ctx.EventManager().EmitEvent(sdk.NewEvent(event, append([]sdk.Attribute{
		attribute(types.AttributeModuleVersion, types.ModuleVersion),
		attribute(types.AttributeObjectID, object),
	}, attributes...)...))
}
