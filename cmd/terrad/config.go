package main

import (
	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"

	serverconfig "github.com/cosmos/cosmos-sdk/server/config"
)

// TerraAppConfig terra specify app config
type TerraAppConfig struct {
	serverconfig.Config

	WASMConfig wasmtypes.NodeConfig `mapstructure:"wasm"`

	Observations ObservationsConfig `mapstructure:"observations"`

	Randomness RandomnessConfig `mapstructure:"randomness"`
}

// ObservationsConfig says where a validator reads what it reports in its vote
// extensions.
type ObservationsConfig struct {
	Sidecar string `mapstructure:"sidecar"`
}

// RandomnessConfig says where a validator keeps its shares of the randomness
// keys.
type RandomnessConfig struct {
	Keys string `mapstructure:"keys"`
}

const observationsTemplate = `
###############################################################################
###                        Observations                                     ###
###############################################################################

[observations]
# Address of observerd on this machine, as "unix:///run/observerd.sock" or
# "http://127.0.0.1:PORT". Without it this validator reports no prices or lists.
sidecar = "{{ .Observations.Sidecar }}"

###############################################################################
###                        Randomness                                       ###
###############################################################################

[randomness]
# Directory with the key shares that beacon-dkg wrote for this validator.
# Without it this validator checks the shares of others and signs none.
keys = "{{ .Randomness.Keys }}"
`

// initAppConfig helps to override default appConfig template and configs.
// return "", nil if no custom configuration is required for the application.
func initAppConfig() (string, interface{}) {
	// Optionally allow the chain developer to overwrite the SDK's default
	// server config.
	srvCfg := serverconfig.DefaultConfig()

	// The SDK's default minimum gas price is set to "" (empty value) inside
	// app.toml. If left empty by validators, the node will halt on startup.
	// However, the chain developer can set a default app.toml value for their
	// validators here.
	//
	// In summary:
	// - if you leave srvCfg.MinGasPrices = "", all validators MUST tweak their
	//   own app.toml config,
	// - if you set srvCfg.MinGasPrices non-empty, validators CAN tweak their
	//   own app.toml to override, or use this default value.
	//
	// In simapp, we set the min gas prices to 0.
	srvCfg.MinGasPrices = "0uluna"
	srvCfg.API.Enable = true
	srvCfg.API.Swagger = true

	terraAppConfig := TerraAppConfig{
		Config:     *srvCfg,
		WASMConfig: wasmtypes.DefaultNodeConfig(),
	}

	terraAppTemplate := serverconfig.DefaultConfigTemplate + wasmtypes.DefaultConfigTemplate() + observationsTemplate

	return terraAppTemplate, terraAppConfig
}
