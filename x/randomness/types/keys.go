package types

import "cosmossdk.io/collections"

const (
	ModuleName = "randomness"
	StoreKey   = ModuleName
)

var (
	ParamsKey  = collections.NewPrefix(1)
	EpochsKey  = collections.NewPrefix(2)
	RoundsKey  = collections.NewPrefix(3)
	PendingKey = collections.NewPrefix(4)
	SharesKey  = collections.NewPrefix(5)
	DrawsKey   = collections.NewPrefix(6)
	AuditsKey  = collections.NewPrefix(7)
	MonthsKey  = collections.NewPrefix(8)
)
