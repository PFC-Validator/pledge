package app

import (
	icq "github.com/cosmos/ibc-apps/modules/async-icq/v8"
	icqtypes "github.com/cosmos/ibc-apps/modules/async-icq/v8/types"
	capabilitytypes "github.com/cosmos/ibc-go/modules/capability/types"
	ibcfee "github.com/cosmos/ibc-go/v11/modules/apps/29-fee"
	ibcfeetypes "github.com/cosmos/ibc-go/v11/modules/apps/29-fee/types"

	// #nosec G702

	"github.com/cosmos/cosmos-sdk/types/module"
	"github.com/cosmos/cosmos-sdk/x/auth"
	authsims "github.com/cosmos/cosmos-sdk/x/auth/simulation"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/cosmos/cosmos-sdk/x/auth/vesting"
	"github.com/cosmos/cosmos-sdk/x/authz"
	authzmodule "github.com/cosmos/cosmos-sdk/x/authz/module"
	"github.com/cosmos/cosmos-sdk/x/bank"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/cosmos/cosmos-sdk/x/crisis"
	crisistypes "github.com/cosmos/cosmos-sdk/x/crisis/types"
	distr "github.com/cosmos/cosmos-sdk/x/distribution"
	distrtypes "github.com/cosmos/cosmos-sdk/x/distribution/types"
	"github.com/cosmos/cosmos-sdk/x/evidence"
	feegrantmodule "github.com/cosmos/cosmos-sdk/x/feegrant/module"
	"github.com/cosmos/cosmos-sdk/x/genutil"
	genutiltypes "github.com/cosmos/cosmos-sdk/x/genutil/types"
	"github.com/cosmos/ibc-go/modules/capability"

	"github.com/cosmos/cosmos-sdk/x/gov"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"

	"github.com/cosmos/cosmos-sdk/x/mint"
	minttypes "github.com/cosmos/cosmos-sdk/x/mint/types"

	consensus "github.com/cosmos/cosmos-sdk/x/consensus"

	"github.com/cosmos/cosmos-sdk/x/params"
	"github.com/cosmos/cosmos-sdk/x/slashing"
	slashingtypes "github.com/cosmos/cosmos-sdk/x/slashing/types"
	"github.com/cosmos/cosmos-sdk/x/staking"

	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/cosmos/cosmos-sdk/x/upgrade"

	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	ibchookstypes "github.com/cosmos/ibc-apps/modules/ibc-hooks/v11/types"
	ica "github.com/cosmos/ibc-go/v11/modules/apps/27-interchain-accounts"
	icatypes "github.com/cosmos/ibc-go/v11/modules/apps/27-interchain-accounts/types"
	"github.com/cosmos/ibc-go/v11/modules/apps/packet-forward-middleware"
	packetforwardtypes "github.com/cosmos/ibc-go/v11/modules/apps/packet-forward-middleware/types"
	ibctransfer "github.com/cosmos/ibc-go/v11/modules/apps/transfer"
	ibctransfertypes "github.com/cosmos/ibc-go/v11/modules/apps/transfer/types"
	ibc "github.com/cosmos/ibc-go/v11/modules/core"

	alliancetypes "github.com/terra-money/core/v2/x/alliance/types"
	feesharetypes "github.com/terra-money/core/v2/x/feeshare/types"
	tokenfactorytypes "github.com/terra-money/core/v2/x/tokenfactory/types"

	vestingtypes "github.com/cosmos/cosmos-sdk/x/auth/vesting/types"
	consensusparamtypes "github.com/cosmos/cosmos-sdk/x/consensus/types"
	evidencetypes "github.com/cosmos/cosmos-sdk/x/evidence/types"
	paramstypes "github.com/cosmos/cosmos-sdk/x/params/types"
	upgradetypes "github.com/cosmos/cosmos-sdk/x/upgrade/types"

	solomachine "github.com/cosmos/ibc-go/v11/modules/light-clients/06-solomachine"
	ibctm "github.com/cosmos/ibc-go/v11/modules/light-clients/07-tendermint"

	ibchooks "github.com/cosmos/ibc-apps/modules/ibc-hooks/v11"
	ratelimit "github.com/cosmos/ibc-go/v11/modules/apps/rate-limiting"
	ratelimittypes "github.com/cosmos/ibc-go/v11/modules/apps/rate-limiting/types"

	"github.com/CosmWasm/wasmd/x/wasm"
	custombankmodule "github.com/terra-money/core/v2/x/bank"
	customwasmodule "github.com/terra-money/core/v2/x/wasm"

	"github.com/terra-money/core/v2/x/tokenfactory"

	"github.com/terra-money/core/v2/x/alliance"
	feeshare "github.com/terra-money/core/v2/x/feeshare"
	"github.com/terra-money/core/v2/x/liquidstaking"
	liquidstakingtypes "github.com/terra-money/core/v2/x/liquidstaking/types"

	"github.com/terra-money/core/v2/x/agents"
	agentstypes "github.com/terra-money/core/v2/x/agents/types"
	"github.com/terra-money/core/v2/x/alliancelp"
	alliancelptypes "github.com/terra-money/core/v2/x/alliancelp/types"
	"github.com/terra-money/core/v2/x/attestation"
	attestationtypes "github.com/terra-money/core/v2/x/attestation/types"
	"github.com/terra-money/core/v2/x/collateral"
	collateraltypes "github.com/terra-money/core/v2/x/collateral/types"
	"github.com/terra-money/core/v2/x/dispatch"
	dispatchtypes "github.com/terra-money/core/v2/x/dispatch/types"
	"github.com/terra-money/core/v2/x/fees"
	feestypes "github.com/terra-money/core/v2/x/fees/types"
	"github.com/terra-money/core/v2/x/incentives"
	incentivestypes "github.com/terra-money/core/v2/x/incentives/types"
	"github.com/terra-money/core/v2/x/intents"
	intentstypes "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/jobs"
	jobstypes "github.com/terra-money/core/v2/x/jobs/types"
	"github.com/terra-money/core/v2/x/liquidationqueue"
	liquidationqueuetypes "github.com/terra-money/core/v2/x/liquidationqueue/types"
	"github.com/terra-money/core/v2/x/liquidity"
	liquiditytypes "github.com/terra-money/core/v2/x/liquidity/types"
	"github.com/terra-money/core/v2/x/listoracle"
	listoracletypes "github.com/terra-money/core/v2/x/listoracle/types"
	"github.com/terra-money/core/v2/x/marketapps"
	marketappstypes "github.com/terra-money/core/v2/x/marketapps/types"
	"github.com/terra-money/core/v2/x/marketdata"
	marketdatatypes "github.com/terra-money/core/v2/x/marketdata/types"
	"github.com/terra-money/core/v2/x/marketexecution"
	marketexecutiontypes "github.com/terra-money/core/v2/x/marketexecution/types"
	"github.com/terra-money/core/v2/x/marketprivacy"
	marketprivacytypes "github.com/terra-money/core/v2/x/marketprivacy/types"
	"github.com/terra-money/core/v2/x/marketrisk"
	marketrisktypes "github.com/terra-money/core/v2/x/marketrisk/types"
	"github.com/terra-money/core/v2/x/obligations"
	obligationstypes "github.com/terra-money/core/v2/x/obligations/types"
	"github.com/terra-money/core/v2/x/operationalrisk"
	operationalrisktypes "github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/payments"
	paymentstypes "github.com/terra-money/core/v2/x/payments/types"
	"github.com/terra-money/core/v2/x/perpetuals"
	perpetualstypes "github.com/terra-money/core/v2/x/perpetuals/types"
	"github.com/terra-money/core/v2/x/policy"
	policytypes "github.com/terra-money/core/v2/x/policy/types"
	"github.com/terra-money/core/v2/x/poolguard"
	poolguardtypes "github.com/terra-money/core/v2/x/poolguard/types"
	"github.com/terra-money/core/v2/x/priceoracle"
	priceoracletypes "github.com/terra-money/core/v2/x/priceoracle/types"
	"github.com/terra-money/core/v2/x/randomness"
	randomnesstypes "github.com/terra-money/core/v2/x/randomness/types"
	"github.com/terra-money/core/v2/x/routes"
	routestypes "github.com/terra-money/core/v2/x/routes/types"
	"github.com/terra-money/core/v2/x/scoring"
	scoringtypes "github.com/terra-money/core/v2/x/scoring/types"
	"github.com/terra-money/core/v2/x/ticker"
	tickertypes "github.com/terra-money/core/v2/x/ticker/types"
	"github.com/terra-money/core/v2/x/topics"
	topicstypes "github.com/terra-money/core/v2/x/topics/types"
	"github.com/terra-money/core/v2/x/vaults"
	vaultstypes "github.com/terra-money/core/v2/x/vaults/types"
	"github.com/terra-money/core/v2/x/voteext"
	voteexttypes "github.com/terra-money/core/v2/x/voteext/types"

	ibcexported "github.com/cosmos/ibc-go/v11/modules/core/exported"
	terrappsparams "github.com/terra-money/core/v2/app/params"

	"github.com/cosmos/cosmos-sdk/x/feegrant"
)

// ModuleBasics defines the module BasicManager is in charge of setting up basic,
// non-dependant module elements, such as codec registration
// and genesis verification.
var ModuleBasics = module.NewBasicManager(
	auth.AppModuleBasic{},
	genutil.NewAppModuleBasic(genutiltypes.DefaultMessageValidator),
	bank.AppModuleBasic{},
	capability.AppModuleBasic{},
	icq.AppModuleBasic{},
	ibcfee.AppModuleBasic{},
	staking.AppModuleBasic{},
	mint.AppModuleBasic{},
	distr.AppModuleBasic{},
	gov.NewAppModuleBasic(getGovProposalHandlers()),
	params.AppModuleBasic{},
	crisis.AppModuleBasic{},
	slashing.AppModuleBasic{},
	ibc.AppModuleBasic{},
	ibctm.AppModuleBasic{},
	solomachine.AppModuleBasic{},
	feegrantmodule.AppModuleBasic{},
	upgrade.AppModuleBasic{},
	evidence.AppModuleBasic{},
	ibctransfer.AppModuleBasic{},
	vesting.AppModuleBasic{},
	ica.AppModuleBasic{},
	packetforward.AppModuleBasic{},
	authzmodule.AppModuleBasic{},
	tokenfactory.AppModuleBasic{},
	ibchooks.AppModuleBasic{},
	ratelimit.AppModuleBasic{},
	wasm.AppModuleBasic{},
	consensus.AppModuleBasic{},
	alliance.AppModuleBasic{},
	feeshare.AppModuleBasic{},
	liquidstaking.AppModuleBasic{},
	fees.AppModuleBasic{},
	marketdata.AppModuleBasic{},
	ticker.AppModuleBasic{},
	scoring.AppModuleBasic{},
	vaults.AppModuleBasic{},
	marketexecution.AppModuleBasic{},
	marketapps.AppModuleBasic{},
	marketprivacy.AppModuleBasic{},
	alliancelp.AppModuleBasic{},
	incentives.AppModuleBasic{},
	liquidity.AppModuleBasic{},
	liquidationqueue.AppModuleBasic{},
	marketrisk.AppModuleBasic{},
	poolguard.AppModuleBasic{},
	perpetuals.AppModuleBasic{},
	policy.AppModuleBasic{},
	randomness.AppModuleBasic{},
	operationalrisk.AppModuleBasic{},
	voteext.AppModuleBasic{},
	priceoracle.AppModuleBasic{},
	listoracle.AppModuleBasic{},
	attestation.AppModuleBasic{},
	agents.AppModuleBasic{},
	intents.AppModuleBasic{},
	collateral.AppModuleBasic{},
	obligations.AppModuleBasic{},
	topics.AppModuleBasic{},
	dispatch.AppModuleBasic{},
	routes.AppModuleBasic{},
	payments.AppModuleBasic{},
	jobs.AppModuleBasic{},
)

// NOTE: Any module instantiated in the module manager that is later modified
// must be passed by reference here.
func appModules(app *TerraApp, encodingConfig terrappsparams.EncodingConfig, skipGenesisInvariants bool) []module.AppModule {
	return []module.AppModule{
		capability.NewAppModule(app.appCodec, *app.Keepers.CapabilityKeeper, false),
		ibcfee.NewAppModule(app.Keepers.IBCFeeKeeper),
		icq.NewAppModule(app.Keepers.ICQKeeper, app.GetSubspace(icqtypes.ModuleName)),
		genutil.NewAppModule(
			app.Keepers.AccountKeeper,
			app.Keepers.StakingKeeper,
			app,
			encodingConfig.TxConfig,
		),
		auth.NewAppModule(app.appCodec, app.Keepers.AccountKeeper, nil),
		vesting.NewAppModule(app.Keepers.AccountKeeper, app.Keepers.BankKeeper).
			WithDonationKeepers(app.Keepers.DistrKeeper, app.Keepers.StakingKeeper),
		custombankmodule.NewAppModule(app.appCodec, app.Keepers.BankKeeper, app.Keepers.AccountKeeper),
		crisis.NewAppModule(&app.Keepers.CrisisKeeper, skipGenesisInvariants, app.GetSubspace(crisistypes.ModuleName)),
		feegrantmodule.NewAppModule(app.appCodec, app.Keepers.AccountKeeper, app.Keepers.BankKeeper, app.Keepers.FeeGrantKeeper, app.interfaceRegistry),
		gov.NewAppModule(app.appCodec, &app.Keepers.GovKeeper, app.Keepers.AccountKeeper, app.Keepers.BankKeeper),
		mint.NewAppModule(app.appCodec, app.Keepers.MintKeeper, app.Keepers.AccountKeeper, nil),
		slashing.NewAppModule(app.appCodec, app.Keepers.SlashingKeeper, app.Keepers.AccountKeeper, app.Keepers.BankKeeper, app.Keepers.StakingKeeper, app.interfaceRegistry),
		distr.NewAppModule(app.appCodec, app.Keepers.DistrKeeper, app.Keepers.AccountKeeper, app.Keepers.BankKeeper, app.Keepers.StakingKeeper),
		staking.NewAppModule(app.appCodec, app.Keepers.StakingKeeper, app.Keepers.AccountKeeper, app.Keepers.BankKeeper),
		consensus.NewAppModule(app.appCodec, app.Keepers.ConsensusParamsKeeper),
		upgrade.NewAppModule(app.Keepers.UpgradeKeeper, app.Keepers.AccountKeeper.AddressCodec()),
		evidence.NewAppModule(app.Keepers.EvidenceKeeper),
		ibc.NewAppModule(app.Keepers.IBCKeeper),
		params.NewAppModule(app.Keepers.ParamsKeeper),
		authzmodule.NewAppModule(app.appCodec, app.Keepers.AuthzKeeper, app.Keepers.AccountKeeper, app.Keepers.BankKeeper, app.interfaceRegistry),
		ibctransfer.NewAppModule(app.Keepers.TransferKeeper),
		ica.NewAppModule(app.Keepers.ICAControllerKeeper, app.Keepers.ICAHostKeeper),
		packetforward.NewAppModule(app.Keepers.PacketForwardKeeper),
		customwasmodule.NewAppModule(app.appCodec, &app.Keepers.WasmKeeper, app.Keepers.StakingKeeper, app.Keepers.AccountKeeper, app.Keepers.BankKeeper, app.MsgServiceRouter()),
		ibchooks.NewAppModule(app.Keepers.AccountKeeper),
		ratelimit.NewAppModule(app.Keepers.RatelimitKeeper),
		tokenfactory.NewAppModule(app.Keepers.TokenFactoryKeeper, app.Keepers.AccountKeeper, app.Keepers.BankKeeper, app.GetSubspace(tokenfactorytypes.ModuleName)),
		alliance.NewAppModule(app.appCodec, app.Keepers.AllianceKeeper, app.Keepers.StakingKeeper, app.Keepers.AccountKeeper, app.Keepers.BankKeeper, app.interfaceRegistry, app.GetSubspace(alliancetypes.ModuleName)),
		feeshare.NewAppModule(app.Keepers.FeeShareKeeper, app.Keepers.AccountKeeper),
		liquidstaking.NewAppModule(app.Keepers.LiquidStakingKeeper),
		fees.NewAppModule(app.Keepers.FeesKeeper),
		marketdata.NewAppModule(app.Keepers.MarketDataKeeper),
		ticker.NewAppModule(app.Keepers.TickerKeeper),
		scoring.NewAppModule(app.Keepers.ScoringKeeper),
		vaults.NewAppModule(app.Keepers.VaultsKeeper),
		marketexecution.NewAppModule(app.Keepers.MarketExecutionKeeper),
		marketapps.NewAppModule(app.Keepers.MarketAppsKeeper),
		marketprivacy.NewAppModule(app.Keepers.MarketPrivacyKeeper),
		alliancelp.NewAppModule(app.Keepers.AllianceLPKeeper),
		incentives.NewAppModule(app.Keepers.IncentivesKeeper),
		liquidity.NewAppModule(app.Keepers.LiquidityKeeper),
		liquidationqueue.NewAppModule(app.Keepers.LiquidationQueueKeeper),
		marketrisk.NewAppModule(app.Keepers.MarketRiskKeeper),
		poolguard.NewAppModule(app.Keepers.PoolGuardKeeper),
		perpetuals.NewAppModule(app.Keepers.PerpetualsKeeper),
		policy.NewAppModule(app.Keepers.PolicyKeeper),
		randomness.NewAppModule(app.Keepers.RandomnessKeeper),
		operationalrisk.NewAppModule(app.Keepers.OperationalRiskKeeper),
		voteext.NewAppModule(app.Keepers.VoteExtKeeper),
		priceoracle.NewAppModule(app.Keepers.PriceOracleKeeper),
		listoracle.NewAppModule(app.Keepers.ListOracleKeeper),
		attestation.NewAppModule(app.Keepers.AttestationKeeper),
		agents.NewAppModule(app.Keepers.AgentsKeeper),
		intents.NewAppModule(app.Keepers.IntentsKeeper),
		collateral.NewAppModule(app.Keepers.CollateralKeeper),
		obligations.NewAppModule(app.Keepers.ObligationsKeeper),
		topics.NewAppModule(app.Keepers.TopicsKeeper),
		routes.NewAppModule(app.Keepers.RoutesKeeper),
		dispatch.NewAppModule(app.Keepers.DispatchKeeper),
		payments.NewAppModule(app.Keepers.PaymentsKeeper),
		jobs.NewAppModule(app.Keepers.JobsKeeper),
		ibctm.NewAppModule(app.Keepers.TMLightClientModule),
	}
}

// NOTE: The genutils module must occur after staking so that pools are
// properly initialized with tokens from genesis accounts.
// NOTE: Capability module must occur first so that it can initialize any capabilities
// so that other modules that want to create or claim capabilities afterwards in InitChain
// can do so safely.
var initGenesisOrder = []string{
	capabilitytypes.ModuleName,
	authtypes.ModuleName,
	banktypes.ModuleName,
	distrtypes.ModuleName,
	stakingtypes.ModuleName,
	slashingtypes.ModuleName,
	govtypes.ModuleName,
	minttypes.ModuleName,
	// Collateral compares its ledgers with the bank balance of its account,
	// so x/bank comes first. It comes before x/crisis, which checks every
	// registered invariant in its own genesis.
	collateraltypes.ModuleName,
	// The same holds for the next two. The manager reads the LP book.
	alliancelptypes.ModuleName,
	incentivestypes.ModuleName,
	liquiditytypes.ModuleName,
	crisistypes.ModuleName,
	genutiltypes.ModuleName,
	evidencetypes.ModuleName,
	authz.ModuleName,
	paramstypes.ModuleName,
	upgradetypes.ModuleName,
	vestingtypes.ModuleName,
	feegrant.ModuleName,
	ibcexported.ModuleName,
	ibctransfertypes.ModuleName,
	icatypes.ModuleName,
	packetforwardtypes.ModuleName,
	tokenfactorytypes.ModuleName,
	ibchookstypes.ModuleName,
	ratelimittypes.ModuleName,
	wasmtypes.ModuleName,
	alliancetypes.ModuleName,
	feesharetypes.ModuleName,
	liquidstakingtypes.ModuleName,
	feestypes.ModuleName,
	marketdatatypes.ModuleName,
	tickertypes.ModuleName,
	scoringtypes.ModuleName,
	// The oracles read no other module, and x/policy may ask the lists.
	voteexttypes.ModuleName,
	priceoracletypes.ModuleName,
	listoracletypes.ModuleName,
	randomnesstypes.ModuleName,
	// Attestation refuses an issuer whose namespace x/policy does not know.
	// The rest follow what they refer to: an obligation names attestations
	// and intents, a delegation its intent, and a queued command an intent.
	policytypes.ModuleName,
	operationalrisktypes.ModuleName,
	attestationtypes.ModuleName,
	intentstypes.ModuleName,
	agentstypes.ModuleName,
	obligationstypes.ModuleName,
	topicstypes.ModuleName,
	paymentstypes.ModuleName,
	jobstypes.ModuleName,
	dispatchtypes.ModuleName,
	// Pools check their custody vaults, and orders their intents and
	// reservations. The two after them check their markets.
	vaultstypes.ModuleName,
	marketexecutiontypes.ModuleName,
	marketprivacytypes.ModuleName,
	marketappstypes.ModuleName,
	// Each compares its custody with the bank. Loans follow the queue that
	// sells their collateral, and perpetual orders their intents.
	liquidationqueuetypes.ModuleName,
	marketrisktypes.ModuleName,
	poolguardtypes.ModuleName,
	perpetualstypes.ModuleName,
	// It compares its open packets with x/ibc.
	routestypes.ModuleName,
	consensusparamtypes.ModuleName,
	icqtypes.ModuleName,
	ibcfeetypes.ModuleName,
}

var preBlockersOrder = []string{
	upgradetypes.ModuleName,
	authtypes.ModuleName,
}

var beginBlockersOrder = []string{
	upgradetypes.ModuleName,
	capabilitytypes.ModuleName,
	minttypes.ModuleName,
	distrtypes.ModuleName,
	slashingtypes.ModuleName,
	evidencetypes.ModuleName,
	stakingtypes.ModuleName,
	authtypes.ModuleName,
	banktypes.ModuleName,
	govtypes.ModuleName,
	crisistypes.ModuleName,
	genutiltypes.ModuleName,
	authz.ModuleName,
	feegrant.ModuleName,
	paramstypes.ModuleName,
	vestingtypes.ModuleName,
	// additional modules
	ibcexported.ModuleName,
	ibctransfertypes.ModuleName,
	icatypes.ModuleName,
	packetforwardtypes.ModuleName,
	ibchookstypes.ModuleName,
	ratelimittypes.ModuleName,
	wasmtypes.ModuleName,
	tokenfactorytypes.ModuleName,
	alliancetypes.ModuleName,
	feesharetypes.ModuleName,
	consensusparamtypes.ModuleName,
	icqtypes.ModuleName,
	ibcfeetypes.ModuleName,
	// It counts the last commit, and what allocates funds in this block reads
	// its scores.
	scoringtypes.ModuleName,
	// It writes down the first height of each month.
	randomnesstypes.ModuleName,
	// It records trips, so it must come before any module that pays out of a
	// registered scope in its begin or end block.
	operationalrisktypes.ModuleName,
	// They apply what became due, each within its own bounds.
	liquidationqueuetypes.ModuleName,
	marketrisktypes.ModuleName,
	poolguardtypes.ModuleName,
	perpetualstypes.ModuleName,
}

var endBlockerOrder = []string{
	capabilitytypes.ModuleName,
	crisistypes.ModuleName,
	govtypes.ModuleName,
	// Before staking, so that a tick's delegations count in this block.
	tickertypes.ModuleName,
	// Liquid staking must run before x/staking. x/staking computes the
	// block's validator update in its end block, and a slash is sized from
	// the power in that update. Stake the module moves or undelegates in a
	// block has to be in that block's update, as a transaction's would be,
	// or a slash for the next height is sized from stake that the entry
	// heights say had already left.
	liquidstakingtypes.ModuleName,
	stakingtypes.ModuleName,
	authtypes.ModuleName,
	banktypes.ModuleName,
	distrtypes.ModuleName,
	slashingtypes.ModuleName,
	minttypes.ModuleName,
	genutiltypes.ModuleName,
	evidencetypes.ModuleName,
	authz.ModuleName,
	feegrant.ModuleName,
	paramstypes.ModuleName,
	upgradetypes.ModuleName,
	vestingtypes.ModuleName,
	// additional non simd modules
	ibcexported.ModuleName,
	ibctransfertypes.ModuleName,
	icatypes.ModuleName,
	packetforwardtypes.ModuleName,
	ibchookstypes.ModuleName,
	ratelimittypes.ModuleName,
	wasmtypes.ModuleName,
	tokenfactorytypes.ModuleName,
	alliancetypes.ModuleName,
	feesharetypes.ModuleName,
	consensusparamtypes.ModuleName,
	icqtypes.ModuleName,
	ibcfeetypes.ModuleName,
	// These only do bounded bookkeeping of their own, so they go last, when
	// every other module has finished the block. Attestation tells
	// x/obligations about withdrawn evidence, which then opens exceptions.
	// Topics prunes old entries.
	attestationtypes.ModuleName,
	obligationstypes.ModuleName,
	topicstypes.ModuleName,
	// It settles exits, when every price and balance of the block is known.
	vaultstypes.ModuleName,
	// It compares balances with its books, so it follows everything that
	// moves money.
	routestypes.ModuleName,
}

func (app *TerraApp) SimulationManager() *module.SimulationManager {
	appCodec := app.appCodec
	// create the simulation manager and define the order of the modules for deterministic simulations
	sm := module.NewSimulationManager(
		auth.NewAppModule(appCodec, app.Keepers.AccountKeeper, authsims.RandomGenesisAccounts),
		authzmodule.NewAppModule(appCodec, app.Keepers.AuthzKeeper, app.Keepers.AccountKeeper, app.Keepers.BankKeeper, app.interfaceRegistry),
		custombankmodule.NewAppModule(appCodec, app.Keepers.BankKeeper, app.Keepers.AccountKeeper),
		feegrantmodule.NewAppModule(appCodec, app.Keepers.AccountKeeper, app.Keepers.BankKeeper, app.Keepers.FeeGrantKeeper, app.interfaceRegistry),
		gov.NewAppModule(appCodec, &app.Keepers.GovKeeper, app.Keepers.AccountKeeper, app.Keepers.BankKeeper),
		mint.NewAppModule(appCodec, app.Keepers.MintKeeper, app.Keepers.AccountKeeper, nil),
		staking.NewAppModule(appCodec, app.Keepers.StakingKeeper, app.Keepers.AccountKeeper, app.Keepers.BankKeeper),
		distr.NewAppModule(appCodec, app.Keepers.DistrKeeper, app.Keepers.AccountKeeper, app.Keepers.BankKeeper, app.Keepers.StakingKeeper),
		slashing.NewAppModule(appCodec, app.Keepers.SlashingKeeper, app.Keepers.AccountKeeper, app.Keepers.BankKeeper, app.Keepers.StakingKeeper, app.interfaceRegistry),
		params.NewAppModule(app.Keepers.ParamsKeeper),
		evidence.NewAppModule(app.Keepers.EvidenceKeeper),
		ibc.NewAppModule(app.Keepers.IBCKeeper),
		ibctransfer.NewAppModule(app.Keepers.TransferKeeper),
		ica.NewAppModule(app.Keepers.ICAControllerKeeper, app.Keepers.ICAHostKeeper),
		customwasmodule.NewAppModule(appCodec, &app.Keepers.WasmKeeper, app.Keepers.StakingKeeper, app.Keepers.AccountKeeper, app.Keepers.BankKeeper, app.BaseApp.MsgServiceRouter()),
		alliance.NewAppModule(appCodec, app.Keepers.AllianceKeeper, app.Keepers.StakingKeeper, app.Keepers.AccountKeeper, app.Keepers.BankKeeper, app.interfaceRegistry, app.Keepers.GetSubspace(alliancetypes.ModuleName)),
		feeshare.NewAppModule(app.Keepers.FeeShareKeeper, app.Keepers.AccountKeeper),
	)

	sm.RegisterStoreDecoders()
	return sm
}
