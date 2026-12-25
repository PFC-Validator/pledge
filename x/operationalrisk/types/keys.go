package types

import "cosmossdk.io/collections"

const (
	ModuleName = "operationalrisk"
	StoreKey   = ModuleName
)

var (
	ParamsKey          = collections.NewPrefix(1)
	ScopesKey          = collections.NewPrefix(2)
	VersionsKey        = collections.NewPrefix(3)
	PendingVersionsKey = collections.NewPrefix(4)
	ChildrenKey        = collections.NewPrefix(5)
	StreamsKey         = collections.NewPrefix(6)
	SignalRecordsKey   = collections.NewPrefix(7)
	UsagesKey          = collections.NewPrefix(8)
	OperationsKey      = collections.NewPrefix(9)
	LegsKey            = collections.NewPrefix(10)
	ReservationsKey    = collections.NewPrefix(11)
	IncidentsKey       = collections.NewPrefix(12)
	ScopeIncidentsKey  = collections.NewPrefix(13)
	ReconciliationsKey = collections.NewPrefix(14)
	RecoveriesKey      = collections.NewPrefix(15)
	DueKey             = collections.NewPrefix(16)
	NextIncidentKey    = collections.NewPrefix(17)
	NextRecoveryKey    = collections.NewPrefix(18)
	ReachedKey         = collections.NewPrefix(19)
)
