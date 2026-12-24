package keeper

import (
	"context"
	"encoding/json"
	"fmt"

	errorsmod "cosmossdk.io/errors"
	wasmkeeper "github.com/CosmWasm/wasmd/x/wasm/keeper"
	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	wasmvmtypes "github.com/CosmWasm/wasmvm/v3/types"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/dispatch/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// Contracts is the part of the wasm keeper that the runtime reads.
type Contracts interface {
	GetContractInfo(ctx context.Context, address sdk.AccAddress) *wasmtypes.ContractInfo
}

// wasm runs CosmWasm contracts with ordinary execute messages without funds.
type wasm struct {
	contracts Contracts
	router    MessageRouter
}

func (wasm) Info() types.RuntimeInfo {
	return types.RuntimeInfo{Runtime: types.Runtime_RUNTIME_WASM, Available: true, Authentication: localState +
		"; the wasm runtime only lets a contract send messages signed by itself"}
}

func (w wasm) info(ctx sdk.Context, b types.Binding) (*wasmtypes.ContractInfo, error) {
	address, err := pledgeway.Address("address", b.Address)
	if err != nil {
		return nil, err
	}
	info := w.contracts.GetContractInfo(ctx, address)
	if info == nil {
		return nil, errorsmod.Wrapf(pledgeway.ErrNotFound, "contract %s", b.Address)
	}
	return info, nil
}

// Accept takes the contract's own word or its admin's, who could replace the
// contract's code and make it say anything.
func (w wasm) Accept(ctx sdk.Context, b types.Binding, signer string) (uint64, error) {
	info, err := w.info(ctx, b)
	if err != nil {
		return 0, err
	}
	if signer != b.Address && (info.Admin == "" || signer != info.Admin) {
		return 0, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "only contract %s or its admin can accept %s", b.Address, b.Id)
	}
	return info.CodeID, nil
}

func (w wasm) Check(ctx sdk.Context, b types.Binding) error {
	info, err := w.info(ctx, b)
	if err != nil {
		return err
	}
	if info.CodeID != b.CodeId {
		return errorsmod.Wrapf(pledgeway.ErrHeld, "contract %s now runs code %d and %s was accepted for code %d", b.Address, info.CodeID, b.Id, b.CodeId)
	}
	return nil
}

func (wasm) Validate(_ sdk.Context, in Invocation) error {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(in.Args, &object); err != nil || object == nil {
		return errorsmod.Wrap(pledgeway.ErrNotAllowed, "the arguments for a contract are one JSON object")
	}
	return nil
}

func (w wasm) Invoke(ctx sdk.Context, in Invocation) ([]byte, []pledgeway.EffectRef, error) {
	sender := types.Caller(in.OriginRuntime, in.Origin)
	if in.Reply {
		sender = types.Replier()
	}
	// The arguments are known to be one JSON value and the method a plain
	// name, so neither can reach outside its place.
	response, err := route(ctx, w.router, &wasmtypes.MsgExecuteContract{
		Sender: sender.String(), Contract: in.Binding.Address, Msg: fmt.Appendf(nil, `{"%s":%s}`, in.Method, in.Args),
	})
	if err != nil {
		return nil, nil, err
	}
	var executed wasmtypes.MsgExecuteContractResponse
	if err := executed.Unmarshal(response.Value); err != nil {
		return nil, nil, err
	}
	return executed.Data, nil, nil
}

// GuardMessenger limits what a contract can do while x/dispatch delivers to
// it: change its own state, query, and send further calls, which only run
// later. Any other message is refused, and fails the delivery unless the
// contract catches that. So nothing reached from a delivery moves coins or
// tokens, or enters another contract or module halfway through its work.
//
// The application adds it with wasmkeeper.WithMessageHandlerDecorator.
func GuardMessenger(next wasmkeeper.Messenger) wasmkeeper.Messenger { return messenger{next} }

type messenger struct{ next wasmkeeper.Messenger }

func (m messenger) DispatchMsg(ctx sdk.Context, contract sdk.AccAddress, port string, msg wasmvmtypes.CosmosMsg) ([]sdk.Event, [][]byte, [][]*codectypes.Any, error) {
	if _, ok := delivering(ctx); ok && (msg.Any == nil || msg.Any.TypeURL != sdk.MsgTypeURL(&types.MsgSendCall{})) {
		return nil, nil, nil, errorsmod.Wrap(pledgeway.ErrNotAllowed, "during a delivery a contract can only send further calls")
	}
	return m.next.DispatchMsg(ctx, contract, port, msg)
}
