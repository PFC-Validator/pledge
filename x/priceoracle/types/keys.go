package types

import "cosmossdk.io/collections"

const (
	ModuleName = "priceoracle"
	StoreKey   = ModuleName
)

var (
	ParamsKey = collections.NewPrefix(1)
	FeedsKey  = collections.NewPrefix(2)
	PricesKey = collections.NewPrefix(3)
	HeldKey   = collections.NewPrefix(4)
	WideKey   = collections.NewPrefix(5)
)
