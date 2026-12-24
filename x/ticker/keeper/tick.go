package keeper

import (
	"errors"
	"fmt"

	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/ticker/types"
)

// EndBlocker ticks every target that is due, in the order of their IDs. It
// has no error to return: whatever a target does, the block goes on and the
// other targets get their tick at the same height.
func (k *Keeper) EndBlocker(ctx sdk.Context) {
	targets, err := k.targets(ctx)
	if err != nil {
		ctx.Logger().Error("cannot read the tick targets", "module", types.ModuleName, "error", err)
		return
	}
	for _, t := range targets {
		if !t.Enabled || t.NextHeight > ctx.BlockHeight() {
			continue
		}
		result, gas, cause := k.tick(ctx, t)
		if cause != nil {
			// The cause is not in an event, because its text may differ
			// between nodes.
			ctx.Logger().Error("tick failed", "module", types.ModuleName, "target", t.Id, "result", result, "error", cause)
		}
		if err := k.record(ctx, t, result, gas); err != nil {
			ctx.Logger().Error("cannot record a tick", "module", types.ModuleName, "target", t.Id, "error", err)
		}
	}
}

// tick calls one contract within its gas limit and keeps its writes and
// events only when the call succeeds.
func (k *Keeper) tick(ctx sdk.Context, t types.Target) (result types.Result, gas uint64, cause error) {
	meter := storetypes.NewGasMeter(t.GasLimit)
	defer func() {
		if r := recover(); r != nil {
			result, cause = types.Result_RESULT_PANIC, fmt.Errorf("panic: %v", r)
			switch r.(type) {
			case storetypes.ErrorOutOfGas, storetypes.ErrorGasOverflow:
				result = types.Result_RESULT_OUT_OF_GAS
			}
		}
		gas = min(meter.GasConsumed(), t.GasLimit)
	}()
	contract, err := sdk.AccAddressFromBech32(t.Contract)
	if err != nil {
		return types.Result_RESULT_ERROR, 0, err
	}
	cached, write := ctx.CacheContext()
	if _, err := k.wasm.Sudo(cached.WithGasMeter(meter), contract, []byte(types.TickMessage)); err != nil {
		if errors.Is(err, sdkerrors.ErrOutOfGas) {
			return types.Result_RESULT_OUT_OF_GAS, 0, err
		}
		return types.Result_RESULT_ERROR, 0, err
	}
	write()
	return types.Result_RESULT_SUCCESS, 0, nil
}

// record moves the target to its next height, whatever the result was, so a
// failed call has used up its turn.
func (k *Keeper) record(ctx sdk.Context, t types.Target, result types.Result, gas uint64) error {
	t.LastHeight, t.LastResult, t.LastGasUsed = ctx.BlockHeight(), result, gas
	t.NextHeight = t.DueAfter(ctx.BlockHeight())
	name := "TickSucceeded"
	if result == types.Result_RESULT_SUCCESS {
		t.Successes++
		t.ConsecutiveFailures = 0
	} else {
		name = "TickFailed"
		t.Failures++
		t.ConsecutiveFailures++
		if t.ConsecutiveFailures >= t.FailureThreshold {
			t.Enabled, t.Suspended, t.NextHeight = false, true, 0
		}
	}
	if err := k.Targets.Set(ctx, t.Id, t); err != nil {
		return err
	}
	emit(ctx, name, t.Id, sdk.NewAttribute("contract", t.Contract), sdk.NewAttribute("result", result.String()),
		number("gas_used", gas), number("consecutive_failures", t.ConsecutiveFailures), number("next_height", t.NextHeight))
	if t.Suspended {
		emit(ctx, "TickTargetSuspended", t.Id, sdk.NewAttribute("contract", t.Contract))
	}
	return nil
}
