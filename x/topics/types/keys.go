// Package types holds the topics module's state, messages and limits.
package types

import "cosmossdk.io/collections"

const (
	// ModuleName names the module and its store.
	ModuleName = "topics"
	StoreKey   = ModuleName

	// ResultSchema is the schema of every result entry.
	ResultSchema = "pledge.topics.v1.Command"

	// CommitmentSize is the length of a SHA-256.
	CommitmentSize = 32
	// MaxReasonBytes bounds a recorded reason.
	MaxReasonBytes = 256
	// MaxArchiveBytes bounds a topic's archive pointer.
	MaxArchiveBytes = 512
)

// Event types.
const (
	EventEntryCommitted  = "EntryCommitted"
	EventCommandResolved = "CommandResolved"
	// EventCommandDeferred reports a try that left a command pending.
	EventCommandDeferred = "CommandDeferred"
	EventTopicCreated    = "TopicCreated"
	EventTopicUpdated    = "TopicUpdated"
)

var (
	ParamsKey      = collections.NewPrefix(1)
	TopicsKey      = collections.NewPrefix(2)
	EntriesKey     = collections.NewPrefix(3)
	CommandsKey    = collections.NewPrefix(4)
	ByStateKey     = collections.NewPrefix(5)
	OperationsKey  = collections.NewPrefix(6)
	TestCountsKey  = collections.NewPrefix(7)
	PruneQueueKey  = collections.NewPrefix(8)
	PruneCursorKey = collections.NewPrefix(9)
)
