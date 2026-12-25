package types

import (
	"cosmossdk.io/collections"
)

const (
	ModuleName = "scoring"
	StoreKey   = ModuleName
)

// ModuleVersion is in every event.
const ModuleVersion = "1"

// The events of the module.
const (
	EventPublished       = "ScoresPublished"
	EventPublishFailed   = "ScoresNotPublished"
	EventScorecardSet    = "ScorecardSet"
	EventScorecardGone   = "ScorecardRemoved"
	EventWeightsSet      = "ScoreWeightsSet"
	EventRated           = "SubjectRated"
	EventPoolsSet        = "WatchedPoolsSet"
	EventAllianceWeights = "AllianceWeightScored"
)

var (
	ParamsKey             = collections.NewPrefix(1)
	StateKey              = collections.NewPrefix(2)
	ScorecardsKey         = collections.NewPrefix(3)
	RatingsKey            = collections.NewPrefix(4)
	PoolsKey              = collections.NewPrefix(5)
	AllianceGaugeKey      = collections.NewPrefix(6)
	ValidatorsKey         = collections.NewPrefix(7)
	PoolRecordsKey        = collections.NewPrefix(8)
	PeriodsKey            = collections.NewPrefix(9)
	ValidatorSnapshotsKey = collections.NewPrefix(10)
	PoolSnapshotsKey      = collections.NewPrefix(11)
	PublicationsKey       = collections.NewPrefix(12)
	ScoresKey             = collections.NewPrefix(13)
	BallotsKey            = collections.NewPrefix(14)
)
