package types

import "cosmossdk.io/collections"

const (
	ModuleName = "policy"
	StoreKey   = ModuleName
)

var (
	ParamsKey         = collections.NewPrefix(1)
	NamespacesKey     = collections.NewPrefix(2)
	RulesKey          = collections.NewPrefix(3)
	RulesVersionsKey  = collections.NewPrefix(4)
	PausesKey         = collections.NewPrefix(5)
	BlockedWalletsKey = collections.NewPrefix(6)
	BeneficiariesKey  = collections.NewPrefix(7)
	ChangesKey        = collections.NewPrefix(8)
	NextChangeKey     = collections.NewPrefix(9)
	FeedsKey          = collections.NewPrefix(10)
	FeedEntriesKey    = collections.NewPrefix(11)
	BudgetsKey        = collections.NewPrefix(12)
	HoldsKey          = collections.NewPrefix(13)
	ScopeClaimsKey    = collections.NewPrefix(14)
)
