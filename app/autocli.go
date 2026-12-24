package app

import (
	autocliv1 "cosmossdk.io/api/cosmos/autocli/v1"

	"github.com/terra-money/core/v2/app/keepers"
	attestationtypes "github.com/terra-money/core/v2/x/attestation/types"
	listoracletypes "github.com/terra-money/core/v2/x/listoracle/types"
	policytypes "github.com/terra-money/core/v2/x/policy/types"
	priceoracletypes "github.com/terra-money/core/v2/x/priceoracle/types"
	voteexttypes "github.com/terra-money/core/v2/x/voteext/types"
)

// pledgewayCommands gives the modules of v2.24 their commands. They bring no
// command code: the services say what the commands take.
func pledgewayCommands() map[string]*autocliv1.ModuleOptions {
	options := make(map[string]*autocliv1.ModuleOptions, len(keepers.PledgewayStoreKeys))
	for _, name := range keepers.PledgewayStoreKeys {
		options[name] = &autocliv1.ModuleOptions{
			Tx:    &autocliv1.ServiceCommandDescriptor{Service: "pledge." + name + ".v1.Msg"},
			Query: &autocliv1.ServiceCommandDescriptor{Service: "pledge." + name + ".v1.Query"},
		}
	}
	// x/voteext has no messages.
	options[voteexttypes.ModuleName].Tx = nil
	// These fields share a name with a flag that every command has.
	for module, method := range map[string]string{priceoracletypes.ModuleName: "GetPrice", listoracletypes.ModuleName: "LookupWallet"} {
		options[module].Query.RpcCommandOptions = []*autocliv1.RpcCommandOptions{{
			RpcMethod: method, FlagOptions: map[string]*autocliv1.FlagOptions{"height": {Name: "at-height"}},
		}}
	}
	options[attestationtypes.ModuleName].Query.RpcCommandOptions = []*autocliv1.RpcCommandOptions{{
		RpcMethod: "VerifyAt", FlagOptions: map[string]*autocliv1.FlagOptions{"height": {Name: "at-height"}},
	}}
	options[policytypes.ModuleName].Tx.RpcCommandOptions = []*autocliv1.RpcCommandOptions{{
		RpcMethod: "PublishFeed", FlagOptions: map[string]*autocliv1.FlagOptions{"sequence": {Name: "feed-sequence"}},
	}}
	return options
}
