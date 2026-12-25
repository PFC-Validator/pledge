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
	// one block trade in a later one. LeastSettleBlocks asks for more.
	MinPhaseBlocks  = 1
	MinSettleBlocks = 2
)

// What the steps of a round cost, in gas as measured on the whole app and
// rounded against the round. Only their proportions matter.
const (
	// revealGas is the least that a reveal uses. It leaves out the signature and
	// the bytes of its transaction, some tens of thousands more. That margin is
	// for traders whose orders are dear to settle, see CollectGas in
	// x/marketexecution.
	revealGas = 100_000
	// orderGas loads one order, takes its money, trades it and gives back what is
	// left.
	orderGas = 460_000
	// closeGas ends one order of an earlier round that is still open.
	closeGas = 90_000
	// loadGas and batchGas are what a step adds however few orders it handles:
	// one that loads, and one that searches together with one that settles. Both
	// include the step's transaction.
	loadGas  = 70_000
	batchGas = 300_000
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
