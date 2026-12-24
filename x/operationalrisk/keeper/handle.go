package keeper

import (
	"context"
	"errors"
	"fmt"
	"slices"

	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"

	"github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

// NativeHandler is how a scope names a module as its handler. version is the
// version of the module's use of this one, not its consensus version.
func NativeHandler(module string, version uint64) types.Handler {
	return types.Handler{
		Address: authtypes.NewModuleAddress(module).String(),
		Code:    fmt.Sprintf("native/%s/%d", module, version),
	}
}

// For returns the handle of one module. The application calls it while it
// wires the keepers and gives each module only its own.
func (k *Keeper) For(module string, version uint64) expected.OperationalRisk {
	h := NativeHandler(module, version)
	if !slices.Contains(k.natives[h.Address], h.Code) {
		k.natives[h.Address] = append(k.natives[h.Address], h.Code)
	}
	return handle{k: k, caller: h}
}

type handle struct {
	k      *Keeper
	caller types.Handler
}

// registered runs do unless nobody registered the scope.
func (h handle) registered(ctx sdk.Context, scope string, do func(sdk.Context) error) error {
	if _, _, err := types.ParseScope(scope); err != nil {
		return err
	}
	if has, err := h.k.Scopes.Has(ctx, scope); err != nil || !has {
		return err
	}
	return atomic(ctx, do)
}

func (h handle) Check(ctx sdk.Context, req types.Request) (types.Decision, error) {
	return h.k.Check(ctx, req)
}

func (h handle) AuthorizeAndConsume(ctx sdk.Context, req types.Request) (op types.Operation, replayed bool, err error) {
	err = h.registered(ctx, req.Scope, func(ctx sdk.Context) (err error) {
		op, replayed, err = h.k.charge(ctx, h.caller, req, consume)
		return err
	})
	return op, replayed, err
}

func (h handle) Record(ctx sdk.Context, req types.Request) (op types.Operation, replayed bool, err error) {
	err = h.registered(ctx, req.Scope, func(ctx sdk.Context) (err error) {
		op, replayed, err = h.k.charge(ctx, h.caller, req, record)
		return err
	})
	return op, replayed, err
}

func (h handle) ReserveRisk(ctx sdk.Context, req types.Request) (op types.Operation, replayed bool, err error) {
	err = h.registered(ctx, req.Scope, func(ctx sdk.Context) (err error) {
		op, replayed, err = h.k.charge(ctx, h.caller, req, reserve)
		return err
	})
	return op, replayed, err
}

func (h handle) CommitRisk(ctx sdk.Context, s types.Settlement) (types.Operation, bool, error) {
	return h.settle(ctx, s, false)
}

func (h handle) ReleaseRisk(ctx sdk.Context, s types.Settlement) (types.Operation, bool, error) {
	return h.settle(ctx, s, true)
}

func (h handle) settle(ctx sdk.Context, s types.Settlement, release bool) (op types.Operation, replayed bool, err error) {
	err = atomic(ctx, func(ctx sdk.Context) (err error) {
		op, replayed, err = h.k.settle(ctx, h.caller, s, release)
		return err
	})
	return op, replayed, err
}

func (h handle) Observe(ctx sdk.Context, scope string, o types.Observation) (outcome types.SignalOutcome, err error) {
	err = h.registered(ctx, scope, func(ctx sdk.Context) (err error) {
		outcome, _, err = h.k.observe(ctx, h.caller.Address, scope, o)
		return err
	})
	return outcome, err
}

func (h handle) Reconcile(ctx sdk.Context, scope string, commitment []byte, snapshotHeight int64, open uint64) error {
	return h.registered(ctx, scope, func(ctx sdk.Context) error {
		return h.k.reconcile(ctx, h.caller.Address, scope, commitment, snapshotHeight, open)
	})
}

// Check answers for any caller, whether or not the scope is registered.
func (k *Keeper) Check(ctx sdk.Context, req types.Request) (types.Decision, error) {
	if err := req.Validate(); err != nil {
		return types.Decision{}, err
	}
	// What is due is applied to a copy, because a question changes nothing.
	ctx, _ = ctx.CacheContext()
	l, err := k.load(ctx, req.Scope)
	if errors.Is(err, pledgeway.ErrNotFound) {
		return types.Decision{Allowed: true}, nil
	}
	if err != nil {
		return types.Decision{}, err
	}
	d, _, _, err := k.decide(ctx, l, req)
	return d, err
}

// ContractInfos is the part of the wasm keeper that WasmContracts needs.
type ContractInfos interface {
	GetContractInfo(ctx context.Context, address sdk.AccAddress) *wasmtypes.ContractInfo
}

// WasmContracts identifies a contract by its code ID. The chain never changes
// what a code ID stands for, and a migration changes the contract's code ID.
func WasmContracts(wasm ContractInfos) types.Contracts { return wasmContracts{wasm} }

type wasmContracts struct{ wasm ContractInfos }

func (w wasmContracts) ContractCode(ctx sdk.Context, address sdk.AccAddress) (string, bool) {
	info := w.wasm.GetContractInfo(ctx, address)
	if info == nil {
		return "", false
	}
	return fmt.Sprintf("wasm/%d", info.CodeID), true
}

// VaultSubjects makes a vault's owner the owner of its scope.
func VaultSubjects(collateral expected.Collateral) types.Subjects { return vaultSubjects{collateral} }

type vaultSubjects struct{ collateral expected.Collateral }

func (v vaultSubjects) SubjectOwner(ctx sdk.Context, ref string) (sdk.AccAddress, error) {
	vault, err := v.collateral.GetVault(ctx, ref)
	if err != nil {
		return nil, err
	}
	return sdk.AccAddressFromBech32(vault.Owner)
}
