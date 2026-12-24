// Package types holds the marketprivacy module's state, messages and limits,
// the schedule of sealed rounds and the hashes that seal an order.
package types

import "cosmossdk.io/collections"

const (
	// ModuleName names the module and its store.
	ModuleName = "marketprivacy"
	StoreKey   = ModuleName
	// ModuleVersion is written to every event.
	ModuleVersion = "1"

	// SaltSize and HashSize are in bytes.
	SaltSize = 32
	HashSize = 32
	// MinPhaseBlocks is the shortest commit or reveal phase, and
	// MinSettleBlocks the shortest settle phase: orders that reach the book in
	// one block trade in a later one.
	MinPhaseBlocks  = 1
	MinSettleBlocks = 2
)

var (
	ParamsKey          = collections.NewPrefix(1)
	VenuesKey          = collections.NewPrefix(2)
	RoundsKey          = collections.NewPrefix(3)
	CommitmentsKey     = collections.NewPrefix(4)
	CommitmentsHashKey = collections.NewPrefix(5)
	RevealsKey         = collections.NewPrefix(6)
	RevealsIntentKey   = collections.NewPrefix(7)
	WaitingKey         = collections.NewPrefix(8)
	InBookKey          = collections.NewPrefix(9)
)

// Event types and attributes.
const (
	EventVenueRegistered = "SealedVenueRegistered"
	EventVenueActive     = "SealedVenueActiveSet"
	EventCommitted       = "OrderSealed"
	EventRevealed        = "OrderRevealed"
	EventLoaded          = "RevealLoaded"
	EventDropped         = "RevealDropped"
	EventRoundSettled    = "RoundSettled"
	EventRoundRemoved    = "RoundRemoved"

	AttributeModuleVersion = "module_version"
	AttributeObjectID      = "object_id"
	AttributeOperationID   = "operation_id"
	AttributeRound         = "round"
	AttributeSequence      = "sequence"
	AttributeCommitter     = "committer"
	AttributeHash          = "hash"
	AttributeActive        = "active"
	AttributeReason        = "reason"
	AttributeBatch         = "batch"
	AttributeBatches       = "batches"
	AttributePrice         = "price"
	AttributeReveals       = "reveals"
	AttributeCommitments   = "commitments"
)
