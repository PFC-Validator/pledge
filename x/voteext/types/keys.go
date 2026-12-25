package types

import "cosmossdk.io/collections"

const (
	ModuleName = "voteext"
	StoreKey   = ModuleName
)

var StatusKey = collections.NewPrefix(1)
