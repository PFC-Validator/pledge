// Package types holds the jobs module's state, messages and limits.
package types

import (
	"math/big"
	"strconv"

	"cosmossdk.io/collections"
	sdkmath "cosmossdk.io/math"
)

const (
	// ModuleName names the module, its store and its account. The Cosmos SDK
	// has a module named "epochs", which this is not.
	ModuleName = "jobs"
	StoreKey   = ModuleName
	// ModuleVersion is written to every event.
	ModuleVersion = "1"

	// MaxPosition bounds heights and times, so that sums cannot overflow.
	MaxPosition = int64(1) << 53
	// MaxWindowEpochs bounds how late a window can close.
	MaxWindowEpochs = 100

	EffectReward = "reward"
	EffectClaim  = "claim"
	EffectVote   = "vote"
	EffectPool   = "pool"
)

var (
	// MaxAmount bounds an amount, as in x/collateral.
	MaxAmount = power(128)
	// MaxWeight bounds a ledger's total, so that a weight times an amount fits
	// in 256 bits.
	MaxWeight = power(120)
)

func power(n uint) sdkmath.Int {
	return sdkmath.NewIntFromBigInt(new(big.Int).Lsh(big.NewInt(1), n))
}

var (
	ParamsKey      = collections.NewPrefix(1)
	ClocksKey      = collections.NewPrefix(2)
	LedgersKey     = collections.NewPrefix(3)
	WeightsKey     = collections.NewPrefix(4)
	TotalsKey      = collections.NewPrefix(5)
	MembersKey     = collections.NewPrefix(6)
	JobsKey        = collections.NewPrefix(7)
	BusyKey        = collections.NewPrefix(8)
	ExecutionsKey  = collections.NewPrefix(9)
	BindingsKey    = collections.NewPrefix(10)
	VotesKey       = collections.NewPrefix(11)
	PoolsKey       = collections.NewPrefix(12)
	OpenPoolsKey   = collections.NewPrefix(13)
	OutstandingKey = collections.NewPrefix(14)
	ClaimsKey      = collections.NewPrefix(15)
)

// OperationID names one epoch of a job.
func OperationID(job string, epoch uint64) string { return job + "/" + strconv.FormatUint(epoch, 10) }

// Event types and attributes.
const (
	EventClockCreated    = "ClockCreated"
	EventLedgerCreated   = "LedgerCreated"
	EventWeightsSet      = "WeightsSet"
	EventJobCreated      = "JobCreated"
	EventJobFunded       = "JobFunded"
	EventJobCancelled    = "JobCancelled"
	EventJobEnded        = "JobEnded"
	EventEpochProgressed = "EpochProgressed"
	EventEpochSucceeded  = "EpochSucceeded"
	EventEpochMissed     = "EpochMissed"
	EventEpochCancelled  = "EpochCancelled"
	EventRewardPaid      = "RewardPaid"
	EventVoteRecorded    = "VoteRecorded"
	EventPoolOpened      = "PoolOpened"
	EventPoolClosed      = "PoolClosed"
	EventShareClaimed    = "ShareClaimed"

	AttributeModuleVersion = "module_version"
	AttributeObjectID      = "object_id"
	AttributeOperationID   = "operation_id"
	AttributeEpoch         = "epoch"
	AttributePosition      = "position"
	AttributeTotal         = "total"
	AttributeKeeper        = "keeper"
	AttributeMember        = "member"
	AttributeRecipient     = "recipient"
	AttributeReservation   = "reservation"
	AttributeDenom         = "denom"
	AttributeAmount        = "amount"
	AttributeWork          = "work"
	AttributeChoice        = "choice"
	AttributeFallback      = "fallback"
	AttributeReason        = "reason"
)
