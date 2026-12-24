package keeper

import (
	"strconv"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/policy/types"
)

const (
	eventPolicyChanged  = "PolicyChanged"
	eventActionPaused   = "ActionPaused"
	eventBudgetConsumed = "BudgetConsumed"

	moduleVersion = "1"
)

func newEvent(name, object string, attributes ...sdk.Attribute) sdk.Event {
	return sdk.NewEvent(name, append([]sdk.Attribute{
		sdk.NewAttribute("module_version", moduleVersion),
		sdk.NewAttribute("object_id", object),
	}, attributes...)...)
}

// emitChanged reports a change to a scope, namespace or feed. version is the
// scope's rules version, or zero when there is none.
func emitChanged(ctx sdk.Context, change, object string, version uint64, initiator, reason string, more ...sdk.Attribute) {
	ctx.EventManager().EmitEvent(newEvent(eventPolicyChanged, object, append([]sdk.Attribute{
		sdk.NewAttribute("change", change),
		sdk.NewAttribute("rules_version", strconv.FormatUint(version, 10)),
		sdk.NewAttribute("effective_height", strconv.FormatInt(ctx.BlockHeight(), 10)),
		sdk.NewAttribute("initiator", initiator),
		sdk.NewAttribute("reason", reason),
	}, more...)...))
}

func emitConsumed(ctx sdk.Context, operation string, amount sdkmath.Int, bucket types.BudgetState) {
	ctx.EventManager().EmitEvent(newEvent(eventBudgetConsumed, bucket.Scope,
		sdk.NewAttribute("operation_id", operation),
		sdk.NewAttribute("denom", bucket.Denom),
		sdk.NewAttribute("amount", amount.String()),
		sdk.NewAttribute("available", bucket.Available.String()),
		sdk.NewAttribute("reserved", bucket.Reserved.String()),
	))
}
