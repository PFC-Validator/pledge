package markettest

import (
	"testing"

	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/runtime"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/operationalrisk/keeper"
	"github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

// The accounts that look after every scope of the fixture.
var (
	Guardian  = Account("guardian")
	requester = Account("requester")
	rec1      = Account("rec1")
	rec2      = Account("rec2")
)

// Risk is the real x/operationalrisk with short ways to use it.
type Risk struct {
	K   *keeper.Keeper
	Msg types.MsgServer
}

// NewRisk opens x/operationalrisk without any scope.
func NewRisk(ctx sdk.Context, key *storetypes.KVStoreKey, policy expected.Policy) *Risk {
	k := keeper.NewKeeper(Codec(), runtime.NewKVStoreService(key), policy, Account("gov"))
	if err := k.InitGenesis(ctx, *types.DefaultGenesis()); err != nil {
		panic(err)
	}
	return &Risk{K: k, Msg: keeper.NewMsgServerImpl(k)}
}

// Permit lists an action for every state up to one.
func Permit(name string, last types.State, budgets ...string) types.Action {
	a := types.Action{Name: name, Budgets: budgets}
	for s := types.State_STATE_NORMAL; s <= last; s++ {
		a.Permitted = append(a.Permitted, s)
	}
	return a
}

// Rolling is a budget of a denom over a number of blocks.
func Rolling(id, denom string, capacity int64, blocks uint64) types.Budget {
	return types.Budget{
		Id: id, Measure: denom, Capacity: sdkmath.NewInt(capacity), MaxBoundaryBurst: sdkmath.NewInt(capacity),
		Algorithm: types.WindowAlgorithm_WINDOW_ALGORITHM_ROLLING, Unit: types.WindowUnit_WINDOW_UNIT_BLOCKS,
		Window: blocks, BucketWidth: 1, Refill: types.RefillRule_REFILL_RULE_EXPIRY,
	}
}

// Watch is a signal of a module, and Above a trip when it reaches a bound.
func Watch(name, unit, module string) types.Signal {
	return types.Signal{
		Name: name, SchemaVersion: 1, Unit: unit, Producer: keeper.NativeHandler(module, 1).Address, Source: "fixture", MaxAgeSeconds: 1_000_000,
		MaxFutureSkewSeconds: 30, StaleState: types.State_STATE_RESTRICTED, ConflictState: types.State_STATE_RESTRICTED, History: 4,
	}
}

func Above(id, signal string, bound, clear int64, target types.State) types.Trigger {
	return types.Trigger{
		Id: id, Kind: types.TriggerKind_TRIGGER_KIND_ABOVE, Signal: signal, Bound: sdkmath.NewInt(bound), ClearBound: sdkmath.NewInt(clear), TargetState: target,
	}
}

// Register gives an object a scope that its module handles and reconciles.
func (r *Risk) Register(t *testing.T, ctx sdk.Context, owner, scope, module string, v types.ScopeVersion) {
	t.Helper()
	h := keeper.NativeHandler(module, 1)
	v.Scope, v.Handler, v.EventVersion = scope, h, types.EventVersion
	v.Recovery = types.RecoveryRule{
		Guardian: Guardian, Requester: requester, Reconciler: h.Address, Authority: []string{rec1, rec2}, Threshold: 2, DelayBlocks: 2, ExpiryBlocks: 50,
	}
	_, err := r.Msg.RegisterScope(ctx, &types.MsgRegisterScope{Owner: owner, NamespaceOwner: owner, Appointment: types.Appointment_APPOINTMENT_GOVERNANCE, Version: v})
	require.NoError(t, err)
}

// Trip restricts a scope as its guardian.
func (r *Risk) Trip(t *testing.T, ctx sdk.Context, scope string, target types.State) {
	t.Helper()
	_, err := r.Msg.Trip(ctx, &types.MsgTrip{Signer: Guardian, Scope: scope, TargetState: target, Reason: "fixture"})
	require.NoError(t, err)
}

// Recover asks for a scope to go back to normal and approves it. It takes
// effect with Finalize after two blocks.
func (r *Risk) Recover(t *testing.T, ctx sdk.Context, scope string, snapshot []byte, version uint64) (uint64, error) {
	t.Helper()
	res, err := r.Msg.RequestRecovery(ctx, &types.MsgRequestRecovery{Requester: requester, Scope: scope, TargetState: types.State_STATE_NORMAL, Snapshot: snapshot, Reason: "fixed"})
	if err != nil {
		return 0, err
	}
	for _, s := range []string{rec1, rec2} {
		if _, err := r.Msg.ApproveRecovery(ctx, &types.MsgApproveRecovery{Signer: s, RecoveryId: res.RecoveryId, TargetState: types.State_STATE_NORMAL, ScopeVersion: version}); err != nil {
			return 0, err
		}
	}
	return res.RecoveryId, nil
}

// Finalize ends a recovery whose delay is over.
func (r *Risk) Finalize(ctx sdk.Context, id uint64) error {
	_, err := r.Msg.FinalizeRecovery(ctx, &types.MsgFinalizeRecovery{Signer: requester, RecoveryId: id})
	return err
}
