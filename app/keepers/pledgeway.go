package keepers

import (
	"strings"

	errorsmod "cosmossdk.io/errors"
	"github.com/cosmos/cosmos-sdk/codec"
	"github.com/cosmos/cosmos-sdk/runtime"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/app/ante/blacklist"
	"github.com/terra-money/core/v2/app/recoverylock"
	attestationkeeper "github.com/terra-money/core/v2/x/attestation/keeper"
	attestationtypes "github.com/terra-money/core/v2/x/attestation/types"
	collateralkeeper "github.com/terra-money/core/v2/x/collateral/keeper"
	collateraltypes "github.com/terra-money/core/v2/x/collateral/types"
	intentskeeper "github.com/terra-money/core/v2/x/intents/keeper"
	intentstypes "github.com/terra-money/core/v2/x/intents/types"
	obligationskeeper "github.com/terra-money/core/v2/x/obligations/keeper"
	obligationstypes "github.com/terra-money/core/v2/x/obligations/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	policykeeper "github.com/terra-money/core/v2/x/policy/keeper"
	policytypes "github.com/terra-money/core/v2/x/policy/types"
	topicskeeper "github.com/terra-money/core/v2/x/topics/keeper"
	topicstypes "github.com/terra-money/core/v2/x/topics/types"
)

// PledgewayStoreKeys are the stores that upgrade v2.24 adds.
var PledgewayStoreKeys = []string{
	policytypes.StoreKey, attestationtypes.StoreKey, intentstypes.StoreKey,
	collateraltypes.StoreKey, obligationstypes.StoreKey, topicstypes.StoreKey,
}

// setPledgewayKeepers builds the six modules and connects them. Which
// handlers exist decides what a transaction does, so the set may depend only
// on the chain ID, never on a node's own configuration.
func (keepers *TerraAppKeepers) setPledgewayKeepers(cdc codec.Codec, chainID, authority string) {
	// The bank hooks are attached to keepers.BankKeeper later. The pointer
	// makes the modules' payments run them.
	bank := &keepers.BankKeeper

	keepers.PolicyKeeper = policykeeper.NewKeeper(
		cdc, runtime.NewKVStoreService(keepers.keys[policytypes.StoreKey]), authority)
	keepers.AttestationKeeper = attestationkeeper.NewKeeper(
		cdc, runtime.NewKVStoreService(keepers.keys[attestationtypes.StoreKey]), keepers.PolicyKeeper, authority)
	keepers.IntentsKeeper = intentskeeper.NewKeeper(
		cdc, runtime.NewKVStoreService(keepers.keys[intentstypes.StoreKey]), keepers.PolicyKeeper, authority)
	keepers.CollateralKeeper = collateralkeeper.NewKeeper(
		cdc, runtime.NewKVStoreService(keepers.keys[collateraltypes.StoreKey]), bank, keepers.PolicyKeeper, authority)
	keepers.ObligationsKeeper = obligationskeeper.NewKeeper(
		cdc, runtime.NewKVStoreService(keepers.keys[obligationstypes.StoreKey]), bank, keepers.PolicyKeeper,
		keepers.AttestationKeeper, keepers.CollateralKeeper, authority)
	keepers.TopicsKeeper = topicskeeper.NewKeeper(
		cdc, runtime.NewKVStoreService(keepers.keys[topicstypes.StoreKey]), keepers.PolicyKeeper, authority)

	// A revoked approval or receipt opens an exception on its obligation.
	keepers.AttestationKeeper.SetHooks(keepers.ObligationsKeeper)

	keepers.IntentsKeeper.RegisterHandler(expected.HandlerFund,
		principalGuard{keepers.ObligationsKeeper.FundHandler(), keepers.RecoveryLock})
	keepers.IntentsKeeper.RegisterHandler(expected.HandlerGuarantee,
		principalGuard{keepers.CollateralKeeper.GuaranteeHandler(), keepers.RecoveryLock})

	keepers.CollateralKeeper.RegisterHandler(expected.HandlerFund, keepers.ObligationsKeeper)
	keepers.CollateralKeeper.RegisterHandler(expected.HandlerGuarantee, keepers.CollateralKeeper)

	keepers.TopicsKeeper.RegisterHandler(expected.HandlerIntentFill, 1, keepers.IntentsKeeper.CommandHandler())
	if isTestChain(chainID) {
		keepers.TopicsKeeper.RegisterHandler(expected.HandlerTest, 1, keepers.TopicsKeeper.TestHandler())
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
	lock *recoverylock.Lock
}

func (g principalGuard) check(ctx sdk.Context, principal string) error {
	addr, err := pledgeway.Address("principal", principal)
	if err != nil {
		return err
	}
	if err := g.lock.CheckPrincipal(ctx, addr); err != nil {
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
	if err := g.check(ctx, intent.Doc.Principal); err != nil {
		return err
	}
	return g.IntentHandler.Open(ctx, intent)
}

// Fill refuses a listed principal. The refusal is not Terminal, because the
// lock ends.
func (g principalGuard) Fill(ctx sdk.Context, intent intentstypes.Intent, req expected.FillRequest) ([]pledgeway.EffectRef, error) {
	if err := g.check(ctx, intent.Doc.Principal); err != nil {
		return nil, err
	}
	return g.IntentHandler.Fill(ctx, intent, req)
}
