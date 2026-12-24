package observe

import (
	"encoding/hex"
	"fmt"
	"slices"
	"strings"

	"github.com/cosmos/cosmos-sdk/types/bech32"
)

// Network tells how a chain writes its addresses.
type Network struct {
	// ID is the CAIP-2 ID, such as "eip155:1".
	ID string `json:"id"`
	// Prefix is the bech32 prefix of a Cosmos chain.
	Prefix string `json:"prefix,omitempty"`
}

func findNetwork(networks []Network, id string) (Network, bool) {
	i := slices.IndexFunc(networks, func(n Network) bool { return n.ID == id })
	if i < 0 {
		return Network{}, false
	}
	return networks[i], true
}

// Parse returns the address's canonical bytes, which are the same for every
// way of writing it.
func (n Network) Parse(address string) ([]byte, error) {
	switch {
	case strings.HasPrefix(n.ID, "eip155:"):
		b, err := hex.DecodeString(strings.TrimPrefix(strings.ToLower(address), "0x"))
		if err != nil || len(b) != 20 {
			return nil, fmt.Errorf("%.80q is not an address on %s", address, n.ID)
		}
		return b, nil
	case strings.HasPrefix(n.ID, "cosmos:") && n.Prefix != "":
		prefix, b, err := bech32.DecodeAndConvert(address)
		if err != nil || prefix != n.Prefix || len(b) == 0 {
			return nil, fmt.Errorf("%.80q is not an address on %s", address, n.ID)
		}
		return b, nil
	}
	return nil, fmt.Errorf("the addresses of network %.80q are not supported", n.ID)
}
