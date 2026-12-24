package app

import (
	autocliv1 "cosmossdk.io/api/cosmos/autocli/v1"

	"github.com/terra-money/core/v2/app/keepers"
	alliancelptypes "github.com/terra-money/core/v2/x/alliancelp/types"
	attestationtypes "github.com/terra-money/core/v2/x/attestation/types"
	jobstypes "github.com/terra-money/core/v2/x/jobs/types"
	listoracletypes "github.com/terra-money/core/v2/x/listoracle/types"
	marketdatatypes "github.com/terra-money/core/v2/x/marketdata/types"
	policytypes "github.com/terra-money/core/v2/x/policy/types"
	priceoracletypes "github.com/terra-money/core/v2/x/priceoracle/types"
	randomnesstypes "github.com/terra-money/core/v2/x/randomness/types"
	voteexttypes "github.com/terra-money/core/v2/x/voteext/types"
)

// pledgewayCommands gives the modules of v2.24 their commands. They bring no
// command code: the services say what the commands take.
func pledgewayCommands() map[string]*autocliv1.ModuleOptions {
	options := make(map[string]*autocliv1.ModuleOptions, len(keepers.PledgewayModules))
	for _, name := range keepers.PledgewayModules {
		options[name] = &autocliv1.ModuleOptions{
			Tx:    &autocliv1.ServiceCommandDescriptor{Service: "pledge." + name + ".v1.Msg"},
			Query: &autocliv1.ServiceCommandDescriptor{Service: "pledge." + name + ".v1.Query"},
		}
	}
	// The store key of the LP book is not the name of its services.
	options[alliancelptypes.ModuleName].Tx.Service = "pledge.alliancelp.v1.Msg"
	options[alliancelptypes.ModuleName].Query.Service = "pledge.alliancelp.v1.Query"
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
	options[marketdatatypes.ModuleName].Query.RpcCommandOptions = []*autocliv1.RpcCommandOptions{{
		RpcMethod: "AssetByReference", FlagOptions: map[string]*autocliv1.FlagOptions{"chain_id": {Name: "asset-chain-id"}},
	}}
	options[policytypes.ModuleName].Tx.RpcCommandOptions = []*autocliv1.RpcCommandOptions{{
		RpcMethod: "PublishFeed", FlagOptions: map[string]*autocliv1.FlagOptions{"sequence": {Name: "feed-sequence"}},
	}}
	options[alliancelptypes.ModuleName].Tx.RpcCommandOptions = []*autocliv1.RpcCommandOptions{{
		RpcMethod: "SettleHarvest", FlagOptions: map[string]*autocliv1.FlagOptions{"sequence": {Name: "harvest-sequence"}},
	}}
	options[jobstypes.ModuleName].Tx.RpcCommandOptions = []*autocliv1.RpcCommandOptions{{
		RpcMethod: "SetWeights", FlagOptions: map[string]*autocliv1.FlagOptions{"ledger": {Name: "job-ledger"}},
	}}
	options[randomnesstypes.ModuleName].Query.RpcCommandOptions = []*autocliv1.RpcCommandOptions{
		{RpcMethod: "GetDraw", Use: "draw [draw]", PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "draw"}}},
		{RpcMethod: "Proof", Use: "proof [draw]", PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "draw"}}},
		{RpcMethod: "GetRound", Use: "round [epoch] [round]", PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "epoch"}, {ProtoField: "round"}}},
	}
	return options
}
