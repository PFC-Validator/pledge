// Package keeper implements x/topics: ordered logs of events, commands and
// results that a consumer replays from any cursor.
package keeper

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"cosmossdk.io/collections"
	corestore "cosmossdk.io/core/store"
	errorsmod "cosmossdk.io/errors"
	"cosmossdk.io/log/v2"
	"github.com/cosmos/cosmos-sdk/codec"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	"github.com/terra-money/core/v2/x/topics/types"
)

type handlerKey struct {
	name    string
	version uint32
}

// Keeper owns the logs and the command records.
type Keeper struct {
	authority string
	policy    expected.Policy
	handlers  map[handlerKey]expected.CommandHandler

	Schema  collections.Schema
	Params  collections.Item[types.Params]
	Topics  collections.Map[string, types.Topic]
	Entries collections.Map[collections.Pair[string, uint64], types.Entry]
	// Commands and Operations are kept for ever, so that an ID is never
	// accepted for a second request.
	Commands   collections.Map[collections.Pair[string, string], types.Command]
	Operations pledgeway.Operations
	// ByState finds a topic's commands in one state, in sequence order.
	ByState    collections.Map[collections.Triple[string, int32, uint64], string]
	TestCounts collections.Map[string, uint64]
	// PruneQueue holds the topics that may have entries to remove, and
	// PruneCursor the last one served, so that each gets its turn.
	PruneQueue  collections.KeySet[string]
	PruneCursor collections.Item[string]
}

// NewKeeper wires the keeper.
func NewKeeper(cdc codec.BinaryCodec, store corestore.KVStoreService, policy expected.Policy, authority string) *Keeper {
	sb := collections.NewSchemaBuilder(store)
	k := &Keeper{
		authority: authority, policy: policy, handlers: make(map[handlerKey]expected.CommandHandler),
		Params:  collections.NewItem(sb, types.ParamsKey, "params", codec.CollValue[types.Params](cdc)),
		Topics:  collections.NewMap(sb, types.TopicsKey, "topics", collections.StringKey, codec.CollValue[types.Topic](cdc)),
		Entries: collections.NewMap(sb, types.EntriesKey, "entries", collections.PairKeyCodec(collections.StringKey, collections.Uint64Key), codec.CollValue[types.Entry](cdc)),
		Commands: collections.NewMap(sb, types.CommandsKey, "commands",
			collections.PairKeyCodec(collections.StringKey, collections.StringKey), codec.CollValue[types.Command](cdc)),
		Operations: pledgeway.NewOperations(sb, types.OperationsKey, cdc),
		ByState: collections.NewMap(sb, types.ByStateKey, "commands_by_state",
			collections.TripleKeyCodec(collections.StringKey, collections.Int32Key, collections.Uint64Key), collections.StringValue),
		TestCounts:  collections.NewMap(sb, types.TestCountsKey, "test_counts", collections.StringKey, collections.Uint64Value),
		PruneQueue:  collections.NewKeySet(sb, types.PruneQueueKey, "prune_queue", collections.StringKey),
		PruneCursor: collections.NewItem(sb, types.PruneCursorKey, "prune_cursor", collections.StringValue),
	}
	schema, err := sb.Build()
	if err != nil {
		panic(err)
	}
	k.Schema = schema
	return k
}

// RegisterHandler adds a command handler while the application is wired. It
// panics on a repeated or invalid one.
func (k *Keeper) RegisterHandler(name string, version uint32, h expected.CommandHandler) {
	key := handlerKey{name, version}
	if err := pledgeway.ValidateID(name, types.MaxIDLength); err != nil {
		panic(err)
	}
	if _, dup := k.handlers[key]; dup || version == 0 || h == nil {
		panic(fmt.Sprintf("topics: handler %s version %d is repeated or invalid", name, version))
	}
	k.handlers[key] = h
}

func (k *Keeper) logger(ctx sdk.Context) log.Logger {
	return ctx.Logger().With("module", "x/"+types.ModuleName)
}

func (k *Keeper) topic(ctx context.Context, id string) (types.Topic, error) {
	if _, _, err := pledgeway.ParseRef(id, types.MaxIDLength); err != nil {
		return types.Topic{}, err
	}
	t, err := k.Topics.Get(ctx, id)
	if errors.Is(err, collections.ErrNotFound) {
		return t, errorsmod.Wrapf(pledgeway.ErrNotFound, "topic %s", id)
	}
	return t, err
}

func (k *Keeper) command(ctx context.Context, topic, id string) (types.Command, error) {
	if err := pledgeway.ValidateID(id, types.MaxIDLength); err != nil {
		return types.Command{}, err
	}
	c, err := k.Commands.Get(ctx, collections.Join(topic, id))
	if errors.Is(err, collections.ErrNotFound) {
		return c, errorsmod.Wrapf(pledgeway.ErrNotFound, "command %s of %s", id, topic)
	}
	return c, err
}

// append gives the entry the topic's next sequence and stores both. It is the
// only place that assigns a sequence.
func (k *Keeper) append(ctx sdk.Context, t types.Topic, e types.Entry, operation string) (uint64, error) {
	e.Topic, e.Sequence, e.Height, e.UnixTime = t.Id, t.NextSequence, ctx.BlockHeight(), ctx.BlockTime().Unix()
	if len(e.Commitment) == 0 {
		e.Commitment = pledgeway.Hash(e.Payload)
	}
	if t.Visibility == types.Visibility_VISIBILITY_RESTRICTED {
		e.Payload = nil
	}
	if err := k.Entries.Set(ctx, collections.Join(t.Id, e.Sequence), e); err != nil {
		return 0, err
	}
	t.NextSequence++
	if err := k.setTopic(ctx, t); err != nil {
		return 0, err
	}
	emit(ctx, types.EventEntryCommitted, t.Id, operation,
		sdk.NewAttribute("sequence", strconv.FormatUint(e.Sequence, 10)),
		sdk.NewAttribute("kind", e.Kind.String()),
		sdk.NewAttribute("publisher", e.Publisher),
		sdk.NewAttribute("schema", e.Schema),
		sdk.NewAttribute("commitment", fmt.Sprintf("%x", e.Commitment)),
		sdk.NewAttribute("policy_version", strconv.FormatUint(t.PolicyVersion, 10)))
	return e.Sequence, nil
}

// setTopic stores the topic and queues it for pruning when it holds more than
// it has to keep.
func (k *Keeper) setTopic(ctx context.Context, t types.Topic) error {
	if t.RetainEntries > 0 && t.NextSequence-t.FirstSequence > t.RetainEntries {
		if err := k.PruneQueue.Set(ctx, t.Id); err != nil {
			return err
		}
	}
	return k.Topics.Set(ctx, t.Id, t)
}

// setCommand stores the command and its place in the index. was is its state
// until now, or unspecified for a new command.
func (k *Keeper) setCommand(ctx context.Context, c types.Command, was types.CommandState) error {
	if was != c.State {
		if err := k.ByState.Remove(ctx, collections.Join3(c.Topic, int32(was), c.Sequence)); err != nil {
			return err
		}
		if err := k.ByState.Set(ctx, collections.Join3(c.Topic, int32(c.State), c.Sequence), c.CommandId); err != nil {
			return err
		}
	}
	return k.Commands.Set(ctx, collections.Join(c.Topic, c.CommandId), c)
}

func emit(ctx sdk.Context, kind, topic, operation string, attrs ...sdk.Attribute) {
	e := sdk.NewEvent(kind, sdk.NewAttribute(sdk.AttributeKeyModule, types.ModuleName), sdk.NewAttribute("version", "1"), sdk.NewAttribute("topic", topic))
	if operation != "" {
		e = e.AppendAttributes(sdk.NewAttribute("operation_id", operation))
	}
	ctx.EventManager().EmitEvent(e.AppendAttributes(attrs...))
}
