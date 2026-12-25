package keepers

import (
	"slices"
	"strings"

	errorsmod "cosmossdk.io/errors"
	"github.com/cosmos/cosmos-sdk/codec"
	"github.com/cosmos/cosmos-sdk/runtime"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/app/ante/blacklist"
	"github.com/terra-money/core/v2/app/recoverylock"
	agentskeeper "github.com/terra-money/core/v2/x/agents/keeper"
	agentstypes "github.com/terra-money/core/v2/x/agents/types"
	alliancelptypes "github.com/terra-money/core/v2/x/alliancelp/types"
	attestationkeeper "github.com/terra-money/core/v2/x/attestation/keeper"
	attestationtypes "github.com/terra-money/core/v2/x/attestation/types"
	collateralkeeper "github.com/terra-money/core/v2/x/collateral/keeper"
	collateraltypes "github.com/terra-money/core/v2/x/collateral/types"
	dispatchkeeper "github.com/terra-money/core/v2/x/dispatch/keeper"
	dispatchtypes "github.com/terra-money/core/v2/x/dispatch/types"
	feeskeeper "github.com/terra-money/core/v2/x/fees/keeper"
	feestypes "github.com/terra-money/core/v2/x/fees/types"
	incentivestypes "github.com/terra-money/core/v2/x/incentives/types"
	intentskeeper "github.com/terra-money/core/v2/x/intents/keeper"
	intentstypes "github.com/terra-money/core/v2/x/intents/types"
	jobskeeper "github.com/terra-money/core/v2/x/jobs/keeper"
	jobstypes "github.com/terra-money/core/v2/x/jobs/types"
	liquidationqueuetypes "github.com/terra-money/core/v2/x/liquidationqueue/types"
	liquiditytypes "github.com/terra-money/core/v2/x/liquidity/types"
	liquidstakingkeeper "github.com/terra-money/core/v2/x/liquidstaking/keeper"
	listoraclekeeper "github.com/terra-money/core/v2/x/listoracle/keeper"
	listoracletypes "github.com/terra-money/core/v2/x/listoracle/types"
	marketappskeeper "github.com/terra-money/core/v2/x/marketapps/keeper"
	marketappstypes "github.com/terra-money/core/v2/x/marketapps/types"
	marketdatakeeper "github.com/terra-money/core/v2/x/marketdata/keeper"
	marketdatatypes "github.com/terra-money/core/v2/x/marketdata/types"
	marketexecutionkeeper "github.com/terra-money/core/v2/x/marketexecution/keeper"
	marketexecutiontypes "github.com/terra-money/core/v2/x/marketexecution/types"
	marketprivacykeeper "github.com/terra-money/core/v2/x/marketprivacy/keeper"
	marketprivacytypes "github.com/terra-money/core/v2/x/marketprivacy/types"
	marketrisktypes "github.com/terra-money/core/v2/x/marketrisk/types"
	obligationskeeper "github.com/terra-money/core/v2/x/obligations/keeper"
	obligationstypes "github.com/terra-money/core/v2/x/obligations/types"
	operationalriskkeeper "github.com/terra-money/core/v2/x/operationalrisk/keeper"
	operationalrisktypes "github.com/terra-money/core/v2/x/operationalrisk/types"
	paymentskeeper "github.com/terra-money/core/v2/x/payments/keeper"
	paymentstypes "github.com/terra-money/core/v2/x/payments/types"
	perpetualstypes "github.com/terra-money/core/v2/x/perpetuals/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	policykeeper "github.com/terra-money/core/v2/x/policy/keeper"
	policytypes "github.com/terra-money/core/v2/x/policy/types"
	poolguardtypes "github.com/terra-money/core/v2/x/poolguard/types"
	priceoraclekeeper "github.com/terra-money/core/v2/x/priceoracle/keeper"
	priceoracletypes "github.com/terra-money/core/v2/x/priceoracle/types"
	randomnesskeeper "github.com/terra-money/core/v2/x/randomness/keeper"
	randomnesstypes "github.com/terra-money/core/v2/x/randomness/types"
	routeskeeper "github.com/terra-money/core/v2/x/routes/keeper"
	routestypes "github.com/terra-money/core/v2/x/routes/types"
	scoringtypes "github.com/terra-money/core/v2/x/scoring/types"
	tickerkeeper "github.com/terra-money/core/v2/x/ticker/keeper"
	tickertypes "github.com/terra-money/core/v2/x/ticker/types"
	topicskeeper "github.com/terra-money/core/v2/x/topics/keeper"
	topicstypes "github.com/terra-money/core/v2/x/topics/types"
	vaultskeeper "github.com/terra-money/core/v2/x/vaults/keeper"
	vaultstypes "github.com/terra-money/core/v2/x/vaults/types"
	voteextkeeper "github.com/terra-money/core/v2/x/voteext/keeper"
	voteexttypes "github.com/terra-money/core/v2/x/voteext/types"
)

// PledgewayModules are the modules that upgrade v2.24 adds.
var PledgewayModules = []string{
	policytypes.ModuleName, attestationtypes.ModuleName, intentstypes.ModuleName,
	collateraltypes.ModuleName, obligationstypes.ModuleName, topicstypes.ModuleName,
	operationalrisktypes.ModuleName, agentstypes.ModuleName,
	voteexttypes.ModuleName, priceoracletypes.ModuleName, listoracletypes.ModuleName, randomnesstypes.ModuleName,
	paymentstypes.ModuleName, jobstypes.ModuleName, routestypes.ModuleName, dispatchtypes.ModuleName,
	feestypes.ModuleName, marketdatatypes.ModuleName, tickertypes.ModuleName, vaultstypes.ModuleName,
	marketexecutiontypes.ModuleName, marketprivacytypes.ModuleName, marketappstypes.ModuleName,
	liquidationqueuetypes.ModuleName, marketrisktypes.ModuleName, poolguardtypes.ModuleName, perpetualstypes.ModuleName,
	alliancelptypes.ModuleName, incentivestypes.ModuleName, liquiditytypes.ModuleName, scoringtypes.ModuleName,
}

// PledgewayStoreKeys are the stores of these modules. No store's name may
// begin another one, so x/fees, next to x/feeshare, has one of its own.
var PledgewayStoreKeys = func() []string {
	keys := slices.Clone(PledgewayModules)
	keys[slices.Index(keys, feestypes.ModuleName)] = feestypes.StoreKey
	return keys
}()

// PledgewayAccounts are the module accounts that upgrade v2.24 adds.
var PledgewayAccounts = []string{
	collateraltypes.ModuleName, jobstypes.ModuleName, feestypes.ModuleName, vaultstypes.ModuleName,
	alliancelptypes.SimulatedAccount, incentivestypes.ModuleName,
}

// setPledgewayKeepers builds the modules of v2.24 and connects them. Which
// handlers exist decides what a transaction does, so the set may depend only
// on the chain ID, never on a node's own configuration.
func (keepers *TerraAppKeepers) setPledgewayKeepers(cdc codec.Codec, router dispatchkeeper.MessageRouter, chainID, authority string) {
	// The bank hooks are attached to keepers.BankKeeper later. The pointer
	// makes the modules' payments run them.
	bank := &keepers.BankKeeper
	pool := communityPool{&keepers.DistrKeeper, bank}

	keepers.PolicyKeeper = policykeeper.NewKeeper(
		cdc, runtime.NewKVStoreService(keepers.keys[policytypes.StoreKey]), authority)
	keepers.AgentsKeeper = agentskeeper.NewKeeper(
		cdc, runtime.NewKVStoreService(keepers.keys[agentstypes.StoreKey]), authority)
	// Every module that pays asks this policy, so that a payment made for a
	// delegate is also checked against its mandate.
	paying := keepers.AgentsKeeper.GuardPolicy(keepers.PolicyKeeper)
	keepers.AttestationKeeper = attestationkeeper.NewKeeper(
		cdc, runtime.NewKVStoreService(keepers.keys[attestationtypes.StoreKey]), keepers.PolicyKeeper, authority)
	keepers.IntentsKeeper = intentskeeper.NewKeeper(
		cdc, runtime.NewKVStoreService(keepers.keys[intentstypes.StoreKey]), keepers.PolicyKeeper, authority)
	keepers.OperationalRiskKeeper = operationalriskkeeper.NewKeeper(
		cdc, runtime.NewKVStoreService(keepers.keys[operationalrisktypes.StoreKey]), keepers.PolicyKeeper, authority)
	keepers.CollateralKeeper = collateralkeeper.NewKeeper(
		cdc, runtime.NewKVStoreService(keepers.keys[collateraltypes.StoreKey]), bank, paying,
		keepers.OperationalRiskKeeper.For(collateraltypes.ModuleName, 1), authority)
	keepers.ObligationsKeeper = obligationskeeper.NewKeeper(
		cdc, runtime.NewKVStoreService(keepers.keys[obligationstypes.StoreKey]), bank, pool, paying,
		keepers.AttestationKeeper, keepers.CollateralKeeper, authority)
	keepers.TopicsKeeper = topicskeeper.NewKeeper(
		cdc, runtime.NewKVStoreService(keepers.keys[topicstypes.StoreKey]), keepers.PolicyKeeper, authority)
	keepers.PaymentsKeeper = paymentskeeper.NewKeeper(
		cdc, runtime.NewKVStoreService(keepers.keys[paymentstypes.StoreKey]), paying, keepers.CollateralKeeper, keepers.IntentsKeeper, authority)
	keepers.JobsKeeper = jobskeeper.NewKeeper(
		cdc, runtime.NewKVStoreService(keepers.keys[jobstypes.StoreKey]), keepers.AccountKeeper, bank, paying, keepers.CollateralKeeper, authority)

	keepers.PriceOracleKeeper = priceoraclekeeper.NewKeeper(
		cdc, runtime.NewKVStoreService(keepers.keys[priceoracletypes.StoreKey]), authority)
	keepers.MarketDataKeeper = marketdatakeeper.NewKeeper(
		cdc, runtime.NewKVStoreService(keepers.keys[marketdatatypes.StoreKey]), keepers.PriceOracleKeeper,
		map[string]marketdatatypes.RateProvider{
			"liquidstaking": marketdatakeeper.LiquidStakingRate{Query: liquidstakingkeeper.NewQueryServerImpl(keepers.LiquidStakingKeeper)},
		}, nil, authority)
	keepers.FeesKeeper = feeskeeper.NewKeeper(
		cdc, runtime.NewKVStoreService(keepers.keys[feestypes.StoreKey]), bank, pool, authority)
	// The wasm keeper is built later. The pointer finds it then.
	keepers.TickerKeeper = tickerkeeper.NewKeeper(
		cdc, runtime.NewKVStoreService(keepers.keys[tickertypes.StoreKey]), &keepers.WasmKeeper, authority)
	keepers.ListOracleKeeper = listoraclekeeper.NewKeeper(
		cdc, runtime.NewKVStoreService(keepers.keys[listoracletypes.StoreKey]), authority)
	// A feed that is a list source is answered by the validators' list, and
	// every other feed by its publisher.
	keepers.PolicyKeeper.SetWalletFeeds(keepers.ListOracleKeeper.WalletFeeds(keepers.PolicyKeeper.WalletFeeds()))
	keepers.VaultsKeeper = vaultskeeper.NewKeeper(
		cdc, runtime.NewKVStoreService(keepers.keys[vaultstypes.StoreKey]), bank, vaultskeeper.CollateralCustody(keepers.CollateralKeeper),
		keepers.MarketDataKeeper, bank, paying, policykeeper.NewMsgServerImpl(keepers.PolicyKeeper), authority)
	keepers.MarketPrivacyKeeper = marketprivacykeeper.NewKeeper(
		cdc, runtime.NewKVStoreService(keepers.keys[marketprivacytypes.StoreKey]), keepers.IntentsKeeper, authority)
	keepers.MarketExecutionKeeper = marketexecutionkeeper.NewKeeper(
		cdc, runtime.NewKVStoreService(keepers.keys[marketexecutiontypes.StoreKey]), bank, keepers.CollateralKeeper,
		keepers.IntentsKeeper, keepers.MarketPrivacyKeeper.GuardPolicy(paying), keepers.FeesKeeper.TradeFees(), authority)
	keepers.MarketPrivacyKeeper.SetExecution(marketprivacykeeper.ExecutionOf(keepers.MarketExecutionKeeper))
	keepers.MarketAppsKeeper = marketappskeeper.NewKeeper(
		cdc, runtime.NewKVStoreService(keepers.keys[marketappstypes.StoreKey]), keepers.PolicyKeeper,
		keepers.OperationalRiskKeeper.For(marketappstypes.ModuleName, 1), keepers.IntentsKeeper,
		marketappskeeper.MarketsOf(keepers.MarketExecutionKeeper), marketappskeeper.WasmContracts(&keepers.WasmKeeper), authority)
	keepers.VoteExtKeeper = voteextkeeper.NewKeeper(
		cdc, runtime.NewKVStoreService(keepers.keys[voteexttypes.StoreKey]), keepers.StakingKeeper)
	// Every node must have the same slots, because they decide the state.
	keepers.VoteExtKeeper.RegisterSlot(keepers.PriceOracleKeeper.Slot())
	keepers.VoteExtKeeper.RegisterSlot(keepers.ListOracleKeeper.Slot())
	keepers.RandomnessKeeper = randomnesskeeper.NewKeeper(
		cdc, runtime.NewKVStoreService(keepers.keys[randomnesstypes.StoreKey]), keepers.PolicyKeeper, keepers.ObligationsKeeper, authority)
	keepers.VoteExtKeeper.RegisterSlot(keepers.RandomnessKeeper.Slot())

	// The wasm keeper is built later. The pointer finds it then.
	keepers.OperationalRiskKeeper.SetContracts(operationalriskkeeper.WasmContracts(&keepers.WasmKeeper))
	keepers.OperationalRiskKeeper.RegisterSubjects(operationalrisktypes.TypeVault, operationalriskkeeper.VaultSubjects(keepers.CollateralKeeper))

	keepers.setMarketKeepers(cdc, bank, pool, paying, chainID, authority)

	// A revoked approval or receipt opens an exception on its obligation.
	keepers.AttestationKeeper.SetHooks(keepers.ObligationsKeeper)

	keepers.AgentsKeeper.SetIntents(keepers.IntentsKeeper)
	guard := func(name string, h expected.IntentHandler) expected.IntentHandler {
		return keepers.AgentsKeeper.Guard(name, principalGuard{h, keepers.RecoveryLock, keepers.AgentsKeeper})
	}
	keepers.IntentsKeeper.RegisterHandler(expected.HandlerFund,
		guard(expected.HandlerFund, keepers.ObligationsKeeper.FundHandler()))
	keepers.IntentsKeeper.RegisterHandler(expected.HandlerGuarantee,
		guard(expected.HandlerGuarantee, keepers.CollateralKeeper.GuaranteeHandler()))
	keepers.IntentsKeeper.RegisterHandler(expected.HandlerSettle,
		guard(expected.HandlerSettle, keepers.PaymentsKeeper.SettleHandler()))
	keepers.IntentsKeeper.RegisterHandler(expected.HandlerPerpetualOrder,
		guard(expected.HandlerPerpetualOrder, keepers.PerpetualsKeeper.OrderHandler()))
	for name, h := range map[string]expected.IntentHandler{
		expected.HandlerOrder:  keepers.MarketPrivacyKeeper.Guard(keepers.MarketAppsKeeper.Guard(expected.HandlerOrder, keepers.MarketExecutionKeeper.OrderHandler())),
		expected.HandlerQuote:  keepers.MarketAppsKeeper.Guard(expected.HandlerQuote, keepers.MarketExecutionKeeper.QuoteHandler()),
		expected.HandlerAccept: keepers.MarketAppsKeeper.Guard(expected.HandlerAccept, keepers.MarketExecutionKeeper.AcceptHandler()),
	} {
		keepers.IntentsKeeper.RegisterHandler(name, guard(name, h))
		keepers.CollateralKeeper.RegisterHandler(name, keepers.MarketExecutionKeeper)
	}

	keepers.CollateralKeeper.RegisterHandler(expected.HandlerFund, keepers.ObligationsKeeper)
	keepers.CollateralKeeper.RegisterHandler(expected.HandlerGuarantee, keepers.CollateralKeeper)
	keepers.CollateralKeeper.RegisterHandler(expected.HandlerSettle, keepers.PaymentsKeeper)
	keepers.CollateralKeeper.RegisterHandler(expected.HandlerJobPay, keepers.JobsKeeper)

	keepers.TopicsKeeper.RegisterHandler(expected.HandlerIntentFill, 1, keepers.IntentsKeeper.CommandHandler())
	keepers.TopicsKeeper.RegisterHandler(expected.HandlerSettleBatch, 1, keepers.MarketExecutionKeeper.CommandHandler())
	keepers.TopicsKeeper.RegisterHandler(expected.HandlerJobRun, 1, keepers.JobsKeeper.CommandHandler())
	keepers.TopicsKeeper.RegisterHandler(expected.HandlerDrawResult, 1, keepers.RandomnessKeeper.CommandHandler())

	keepers.DispatchKeeper = dispatchkeeper.NewKeeper(
		cdc, runtime.NewKVStoreService(keepers.keys[dispatchtypes.StoreKey]), keepers.PolicyKeeper, dispatchkeeper.Topics(keepers.TopicsKeeper), authority)
	// None of these messages pays anybody.
	keepers.DispatchKeeper.RegisterNative("pledgeway", dispatchkeeper.MessageHandler(router, cdc, map[string]string{
		"reserve": "/pledge.collateral.v1.MsgReserve",
		"publish": "/pledge.topics.v1.MsgPublishEvent",
	}))
	keepers.DispatchKeeper.EnableWasm(&keepers.WasmKeeper, router)
	keepers.DispatchKeeper.SetPrincipalCheck(func(ctx sdk.Context, origin sdk.AccAddress) error {
		return checkPrincipal(ctx, keepers.RecoveryLock, origin)
	})
	keepers.TopicsKeeper.RegisterHandler(dispatchtypes.HandlerCall, dispatchtypes.HandlerVersion, keepers.DispatchKeeper.CallHandler())
	keepers.TopicsKeeper.RegisterHandler(dispatchtypes.HandlerReply, dispatchtypes.HandlerVersion, keepers.DispatchKeeper.ReplyHandler())
	if isTestChain(chainID) {
		keepers.TopicsKeeper.RegisterHandler(expected.HandlerTest, 1, keepers.TopicsKeeper.TestHandler())
	}
}

// setRoutesKeeper builds x/routes, which needs the transfer keeper. The
// simulated CCTP exists on test chains only.
func (keepers *TerraAppKeepers) setRoutesKeeper(cdc codec.Codec, chainID, authority string) {
	keepers.RoutesKeeper = routeskeeper.NewKeeper(
		cdc, runtime.NewKVStoreService(keepers.keys[routestypes.StoreKey]), &keepers.BankKeeper, keepers.AgentsKeeper.GuardPolicy(keepers.PolicyKeeper),
		keepers.OperationalRiskKeeper.For(routestypes.ModuleName, 1), keepers.TransferKeeper, keepers.IBCKeeper.ChannelKeeper, authority)
	keepers.RoutesKeeper.SetPrincipalCheck(func(ctx sdk.Context, principal sdk.AccAddress) error {
		return checkPrincipal(ctx, keepers.RecoveryLock, principal)
	})
	keepers.OperationalRiskKeeper.RegisterSubjects(operationalrisktypes.TypeRoute, keepers.RoutesKeeper.RouteSubjects())
	keepers.OperationalRiskKeeper.RegisterSubjects(operationalrisktypes.TypeIntermediateAccount, keepers.RoutesKeeper.AccountSubjects())
	keepers.TopicsKeeper.RegisterHandler(routestypes.HandlerDispatch, 1, keepers.RoutesKeeper.CommandHandler())
	if isTestChain(chainID) {
		keepers.RoutesKeeper.EnableCCTP(keepers.RoutesKeeper.SimulatedCCTP())
	}
}

// isTestChain names the chains that get the counting test handler. It is an
// allow list, so a chain nobody thought of goes without.
func isTestChain(chainID string) bool {
	return strings.HasPrefix(chainID, "Pledgeway-") || strings.Contains(chainID, "test")
}

// principalGuard applies the recovery lock and the signer blacklist to the
// principal of an intent. The principal signs off chain and anyone may relay
// it, so the ante handler, which looks at message signers, never sees them.
// Checking the fill as well covers an intent that was open beforehand and
// every route to a fill: direct, queued, authz or contract.
type principalGuard struct {
	expected.IntentHandler
	lock   *recoverylock.Lock
	agents *agentskeeper.Keeper
}

// checkSigners applies the lists to the principal and to the delegate, if
// one signed in the principal's place. Neither may have sent the transaction.
func (g principalGuard) checkSigners(ctx sdk.Context, intent intentstypes.Intent) error {
	if err := g.check(ctx, intent.Doc.Principal); err != nil {
		return err
	}
	delegate, err := g.agents.DelegateOf(ctx, intent.Id)
	if err != nil || delegate == "" {
		return err
	}
	return g.check(ctx, delegate)
}

func (g principalGuard) check(ctx sdk.Context, principal string) error {
	addr, err := pledgeway.Address("principal", principal)
	if err != nil {
		return err
	}
	return checkPrincipal(ctx, g.lock, addr)
}

func checkPrincipal(ctx sdk.Context, lock *recoverylock.Lock, addr sdk.AccAddress) error {
	if err := lock.CheckPrincipal(ctx, addr); err != nil {
		return err
	}
	if err := blacklist.CheckAddress(ctx, addr, "principal"); err != nil {
		// A registered error, so that x/topics can store why it waits.
		return errorsmod.Wrap(pledgeway.ErrUnauthorized, err.Error())
	}
	return nil
}

// Open refuses a listed principal before the intent is accepted.
func (g principalGuard) Open(ctx sdk.Context, intent intentstypes.Intent) error {
	if err := g.checkSigners(ctx, intent); err != nil {
		return err
	}
	return g.IntentHandler.Open(ctx, intent)
}

// Fill refuses a listed principal. The refusal is not Terminal, because the
// lock ends.
func (g principalGuard) Fill(ctx sdk.Context, intent intentstypes.Intent, req expected.FillRequest) ([]pledgeway.EffectRef, error) {
	if err := g.checkSigners(ctx, intent); err != nil {
		return nil, err
	}
	return g.IntentHandler.Fill(ctx, intent, req)
}
