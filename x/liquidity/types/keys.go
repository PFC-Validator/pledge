// Package types holds the liquidity manager's state, messages and arithmetic.
package types

import "cosmossdk.io/collections"

const (
	ModuleName = "liquidity"
	StoreKey   = ModuleName
	// ModuleVersion is written to every event.
	ModuleVersion = "1"

	// BasisPoints is the whole.
	BasisPoints = 10_000
	// MaxBlocks bounds every delay and period, about three years of blocks.
	MaxBlocks = 1 << 24

	// MaxAttempts is how many blocks an epoch waits for a price.
	MaxAttempts = 20

	maxExponent   = 18
	maxName       = 128
	maxFeed       = 256
	maxDisclosure = 256
)

var (
	ParamsKey   = collections.NewPrefix(1)
	MandatesKey = collections.NewPrefix(2)
	ReceiptsKey = collections.NewPrefix(3)
)

// Event types.
const (
	EventMandateCreated  = "LiquidityMandateCreated"
	EventConfigScheduled = "LiquidityConfigScheduled"
	EventConfigApplied   = "LiquidityConfigApplied"
	EventConfigDropped   = "LiquidityConfigDropped"
	EventPlanProposed    = "LiquidityPlanProposed"
	EventPlanApproved    = "LiquidityPlanApproved"
	EventScoresNotUsed   = "LiquidityScoresNotUsed"
	EventPlanDropped     = "LiquidityPlanDropped"
	EventStopped         = "LiquidityStopChanged"
	EventEpochOpened     = "LiquidityEpochOpened"
	EventEpochClosed     = "LiquidityEpochClosed"
	EventStepDone        = "LiquidityStepDone"
	EventStepFailed      = "LiquidityStepFailed"
	EventStepDeferred    = "LiquidityStepDeferred"
)

// Reasons for an epoch that ended before it had reached its targets.
const (
	HeldStopped     = "stopped"
	HeldWindingDown = "winding_down"
	HeldNoPlan      = "no_plan"
	HeldNoMark      = "no_mark"
	HeldOverrun     = "overrun"
)
