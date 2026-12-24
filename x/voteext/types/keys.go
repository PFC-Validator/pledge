package types

import "cosmossdk.io/collections"

const (
	ModuleName = "voteext"
	StoreKey   = ModuleName
)

var (
	StatusKey  = collections.NewPrefix(1)
	MembersKey = collections.NewPrefix(2)
	MissingKey = collections.NewPrefix(3)
)
