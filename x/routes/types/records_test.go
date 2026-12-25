package types_test

import (
	"testing"

	sdkmath "cosmossdk.io/math"
	transfertypes "github.com/cosmos/ibc-go/v11/modules/apps/transfer/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/routes/types"
)

func TestArrives(t *testing.T) {
	c := types.IBCConfig{Channel: "channel-0", CounterpartyChannel: "channel-7"}
	for from, to := range map[string]string{
		"uusd":                    "transfer/channel-7/uusd",
		"factory/pledge1x/usd":    "transfer/channel-7/factory/pledge1x/usd",
		"transfer/channel-0/uusd": "uusd",
		"transfer/channel-0/transfer/channel-4/uusd": "transfer/channel-4/uusd",
		"transfer/channel-1/uusd":                    "transfer/channel-7/transfer/channel-1/uusd",
	} {
		require.Equal(t, to, c.Arrives(transfertypes.ExtractDenomFromPath(from)).Path(), from)
	}
}

// The commitment covers every term and the chain.
func TestCommitment(t *testing.T) {
	terms := func() types.Terms {
		return types.Terms{
			Request: "a/b", Route: "a/c", RouteVersion: 1, Applicant: "x", AmountIn: sdkmath.NewInt(3), AmountOut: sdkmath.NewInt(2),
			MaxFee: sdkmath.OneInt(), Beneficiary: "y", Deadline: pledgeway.Deadline{Height: 9},
		}
	}
	seen := map[string]string{}
	add := func(name, chain string, v types.Terms) {
		b, err := v.Commitment(chain)
		require.NoError(t, err)
		require.Len(t, b, 32)
		require.Empty(t, seen[string(b)], name)
		seen[string(b)] = name
	}
	add("none", "chain", terms())
	add("chain", "chain-2", terms())
	for name, change := range map[string]func(*types.Terms){
		"request":     func(v *types.Terms) { v.Request = "a/d" },
		"route":       func(v *types.Terms) { v.Route = "a/d" },
		"version":     func(v *types.Terms) { v.RouteVersion = 2 },
		"applicant":   func(v *types.Terms) { v.Applicant = "z" },
		"in":          func(v *types.Terms) { v.AmountIn = sdkmath.NewInt(4) },
		"out":         func(v *types.Terms) { v.AmountOut = sdkmath.OneInt() },
		"fee":         func(v *types.Terms) { v.MaxFee = sdkmath.ZeroInt() },
		"beneficiary": func(v *types.Terms) { v.Beneficiary = "z" },
		"deadline":    func(v *types.Terms) { v.Deadline.Height = 8 },
	} {
		v := terms()
		change(&v)
		add(name, "chain", v)
	}
}
