package keeper

import (
	"encoding/hex"
	"strconv"

	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/operationalrisk/types"
)

const (
	eventScopeRegistered        = "ScopeRegistered"
	eventScopeVersionProposed   = "ScopeVersionProposed"
	eventScopeVersionApproved   = "ScopeVersionApproved"
	eventScopeVersionCancelled  = "ScopeVersionCancelled"
	eventScopeVersionUpdated    = "ScopeVersionUpdated"
	eventSignalAccepted         = "SignalAccepted"
	eventSignalConflictRecorded = "SignalConflictRecorded"
	eventRiskBudgetConsumed     = "RiskBudgetConsumed"
	eventRiskReserved           = "RiskReserved"
	eventRiskCommitted          = "RiskCommitted"
	eventRiskReleased           = "RiskReleased"
	eventScopeTripped           = "ScopeTripped"
	eventScopeReconciled        = "ScopeReconciled"
	eventRecoveryRequested      = "RecoveryRequested"
	eventRecoveryApproved       = "RecoveryApproved"
	eventRecoveryCancelled      = "RecoveryCancelled"
	eventRecoveryLapsed         = "RecoveryLapsed"
	eventScopeRecovered         = "ScopeRecovered"
)

func attr(key, value string) sdk.Attribute { return sdk.NewAttribute(key, value) }

func number[T ~int64 | ~uint64](key string, n T) sdk.Attribute {
	if n < 0 {
		return attr(key, strconv.FormatInt(int64(n), 10))
	}
	return attr(key, strconv.FormatUint(uint64(n), 10))
}

func hash(key string, b []byte) sdk.Attribute { return attr(key, hex.EncodeToString(b)) }

func emit(ctx sdk.Context, name string, l *live, attributes ...sdk.Attribute) {
	ctx.EventManager().EmitEvent(sdk.NewEvent(name, append([]sdk.Attribute{
		attr("module_version", strconv.Itoa(types.EventVersion)),
		attr("object_id", l.Id),
		number("scope_version", l.Version),
		number("effective_height", ctx.BlockHeight()),
	}, attributes...)...))
}

func emitOperation(ctx sdk.Context, name string, l *live, op types.Operation, attributes ...sdk.Attribute) {
	attributes = append([]sdk.Attribute{attr("operation_id", op.Operation), attr("action", op.Action)}, attributes...)
	if op.Leg != "" {
		attributes = append(attributes, attr("leg", op.Leg))
	}
	for _, c := range op.Charges {
		attributes = append(attributes, attr("charge", c.Budget+":"+c.Amount.String()+":"+c.Measure))
	}
	emit(ctx, name, l, attributes...)
}
