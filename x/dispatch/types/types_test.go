package types_test

import (
	"strings"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/dispatch/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

var (
	owner    = sdk.AccAddress(strings.Repeat("o", 20)).String()
	contract = sdk.AccAddress(strings.Repeat("c", 32)).String()
)

func contractBinding() types.Binding {
	return types.Binding{
		Id: "acme/counter", Owner: owner, ChainId: "test-1", Runtime: types.Runtime_RUNTIME_WASM, Address: contract, Interface: "counter/1",
		Methods: []string{"increment", "reset"}, Topic: "acme/calls", MaxArgsBytes: 10, MaxResultBytes: 10, MaxGas: 10,
	}
}

func TestBindingValidate(t *testing.T) {
	p := types.DefaultParams()
	require.NoError(t, contractBinding().Validate(p))
	account := types.Binding{Id: "acme/me", Owner: owner, ChainId: "test-1", Runtime: types.Runtime_RUNTIME_NATIVE, Address: owner, Interface: "account/1"}
	require.NoError(t, account.Validate(p))
	require.True(t, account.CanSend())
	require.False(t, account.CanReceive())
	account.Methods = []string{"pay"}
	require.Error(t, account.Validate(p), "an account runs nothing")

	for name, edit := range map[string]func(*types.Binding){
		"ID":                 func(b *types.Binding) { b.Id = "counter" },
		"owner":              func(b *types.Binding) { b.Owner = "me" },
		"interface":          func(b *types.Binding) { b.Interface = "" },
		"EVM":                func(b *types.Binding) { b.Runtime = types.Runtime_RUNTIME_EVM },
		"chain":              func(b *types.Binding) { b.ChainId = "" },
		"address":            func(b *types.Binding) { b.Address = "0xaa" },
		"handler":            func(b *types.Binding) { b.Handler = "collateral" },
		"no method":          func(b *types.Binding) { b.Methods = nil },
		"repeated method":    func(b *types.Binding) { b.Methods = []string{"a", "a"} },
		"method with quotes": func(b *types.Binding) { b.Methods = []string{`a":{},"b`} },
		"long method":        func(b *types.Binding) { b.Methods = []string{strings.Repeat("a", types.MaxMethodLength+1)} },
		"many methods":       func(b *types.Binding) { b.Methods = make([]string, p.MaxListLength+1) },
		"topic":              func(b *types.Binding) { b.Topic = "" },
		"no gas":             func(b *types.Binding) { b.MaxGas = 0 },
		"too much gas":       func(b *types.Binding) { b.MaxGas = p.MaxGas + 1 },
		"no arguments":       func(b *types.Binding) { b.MaxArgsBytes = 0 },
		"large results":      func(b *types.Binding) { b.MaxResultBytes = p.MaxResultBytes + 1 },
	} {
		b := contractBinding()
		edit(&b)
		require.Error(t, b.Validate(p), name)
	}
}

// TestCaller keeps every derived identity apart from the others and from the
// origin's own address.
func TestCaller(t *testing.T) {
	seen := map[string]bool{owner: true, contract: true, types.Replier().String(): true}
	for _, runtime := range []types.Runtime{types.Runtime_RUNTIME_NATIVE, types.Runtime_RUNTIME_WASM, types.Runtime_RUNTIME_EVM} {
		for _, address := range []string{owner, contract} {
			caller := types.Caller(runtime, address)
			require.Equal(t, caller, types.Caller(runtime, address))
			require.False(t, seen[caller.String()])
			seen[caller.String()] = true
		}
	}
}

func TestCallIDCoversEveryTerm(t *testing.T) {
	terms := func() types.CallTerms {
		return types.CallTerms{
			ChainId: "test-1", Origin: "acme/me", OriginRuntime: types.Runtime_RUNTIME_NATIVE, OriginAddress: owner, OperationId: "one",
			Target: "acme/counter", Interface: "counter/1", Method: "increment", ArgsHash: []byte{1}, Deadline: pledgeway.Deadline{Height: 1},
			GasLimit: 1, ReplyMethod: "on_reply", ReplyGasLimit: 1, Parent: "a", Depth: 1,
		}
	}
	first, err := terms().ID()
	require.NoError(t, err)
	require.NoError(t, types.ValidateCallID(first))
	require.NoError(t, pledgeway.ValidateID(types.CommandID(first, 4_000_000_000), types.DefaultParams().MaxIdLength))
	seen := map[string]bool{first: true}
	for name, edit := range map[string]func(*types.CallTerms){
		"chain":     func(c *types.CallTerms) { c.ChainId = "test-2" },
		"origin":    func(c *types.CallTerms) { c.Origin = "acme/you" },
		"runtime":   func(c *types.CallTerms) { c.OriginRuntime = types.Runtime_RUNTIME_WASM },
		"address":   func(c *types.CallTerms) { c.OriginAddress = contract },
		"operation": func(c *types.CallTerms) { c.OperationId = "two" },
		"target":    func(c *types.CallTerms) { c.Target = "acme/other" },
		"interface": func(c *types.CallTerms) { c.Interface = "counter/2" },
		"method":    func(c *types.CallTerms) { c.Method = "reset" },
		"arguments": func(c *types.CallTerms) { c.ArgsHash = []byte{2} },
		"deadline":  func(c *types.CallTerms) { c.Deadline.Height = 2 },
		"gas":       func(c *types.CallTerms) { c.GasLimit = 2 },
		"reply":     func(c *types.CallTerms) { c.ReplyMethod = "other" },
		"reply gas": func(c *types.CallTerms) { c.ReplyGasLimit = 2 },
		"parent":    func(c *types.CallTerms) { c.Parent = "b" },
		"depth":     func(c *types.CallTerms) { c.Depth = 2 },
	} {
		c := terms()
		edit(&c)
		id, err := c.ID()
		require.NoError(t, err)
		require.False(t, seen[id], name)
		seen[id] = true
	}
	for _, bad := range []string{"", first[:63], strings.ToUpper(first), first + "00", strings.Repeat("g", 64)} {
		require.Error(t, types.ValidateCallID(bad), bad)
	}
}
