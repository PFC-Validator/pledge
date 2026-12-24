package types

import (
	"encoding/hex"

	"cosmossdk.io/collections"
)

const (
	ModuleName = "listoracle"
	StoreKey   = ModuleName
)

var (
	ParamsKey      = collections.NewPrefix(1)
	SourcesKey     = collections.NewPrefix(2)
	MembershipsKey = collections.NewPrefix(3)
	IndexesKey     = collections.NewPrefix(4)
	CheckpointsKey = collections.NewPrefix(5)
	LoadsKey       = collections.NewPrefix(6)
	HeldKey        = collections.NewPrefix(7)
)

// WalletKey names a wallet in the store.
func WalletKey(network string, address []byte) string {
	return network + "/" + hex.EncodeToString(address)
}
