package keeper

import (
	"fmt"
	"maps"
	"slices"

	errorsmod "cosmossdk.io/errors"
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/dispatch/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// NativeHandler is code of this binary that calls can reach.
type NativeHandler interface {
	// Methods lists what may be called, in a fixed order.
	Methods() []string
	// Validate checks the arguments for this origin.
	Validate(ctx sdk.Context, in Invocation) error
	// Call performs the method for in.Origin, whose identity is verified. It
	// must check that origin's rights itself.
	Call(ctx sdk.Context, in Invocation) ([]byte, []pledgeway.EffectRef, error)
}

const localState = "same-chain state: the chain verified the signer of the message that sent the call, and the call is read from committed state"

// native is the chain's own modules and accounts.
type native struct{ handlers map[string]NativeHandler }

func (n native) Info() types.RuntimeInfo {
	return types.RuntimeInfo{
		Runtime: types.Runtime_RUNTIME_NATIVE, Available: true, Authentication: localState,
		Handlers: slices.Sorted(maps.Keys(n.handlers)),
	}
}

// Accept lets an account accept for itself. A handler is part of the binary,
// so nobody has to accept for it.
func (n native) Accept(ctx sdk.Context, b types.Binding, signer string) (uint64, error) {
	if b.Handler != "" {
		return 0, n.Check(ctx, b)
	}
	if signer != b.Address {
		return 0, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "only %s can accept %s", b.Address, b.Id)
	}
	return 0, nil
}

func (n native) Check(_ sdk.Context, b types.Binding) error {
	if b.Handler == "" {
		return nil
	}
	h, ok := n.handlers[b.Handler]
	if !ok {
		return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "this binary has no native handler %s", b.Handler)
	}
	for _, m := range b.Methods {
		if !slices.Contains(h.Methods(), m) {
			return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "native handler %s has no method %s", b.Handler, m)
		}
	}
	return nil
}

func (n native) Validate(ctx sdk.Context, in Invocation) error {
	return n.handlers[in.Binding.Handler].Validate(ctx, in)
}

func (n native) Invoke(ctx sdk.Context, in Invocation) ([]byte, []pledgeway.EffectRef, error) {
	return n.handlers[in.Binding.Handler].Call(ctx, in)
}

// messages runs listed SDK messages for the origin.
type messages struct {
	router MessageRouter
	cdc    codec.Codec
	urls   map[string]string
}

// MessageHandler lets an origin call SDK messages, by method name. The
// message must be signed by the origin alone, so a call can do nothing that
// the origin could not do itself. List no message that pays anybody.
func MessageHandler(router MessageRouter, cdc codec.Codec, urls map[string]string) NativeHandler {
	for method, url := range urls {
		if err := types.ValidateMethod(method); err != nil {
			panic(err)
		}
		if _, err := cdc.InterfaceRegistry().Resolve(url); err != nil {
			panic(fmt.Sprintf("dispatch: method %s: %v", method, err))
		}
	}
	return messages{router, cdc, urls}
}

func (m messages) Methods() []string { return slices.Sorted(maps.Keys(m.urls)) }

func (m messages) message(in Invocation) (sdk.Msg, error) {
	var msg sdk.Msg
	if err := m.cdc.UnpackAny(&codectypes.Any{TypeUrl: m.urls[in.Method], Value: in.Args}, &msg); err != nil {
		return nil, errorsmod.Wrapf(pledgeway.ErrNotAllowed, "arguments of %s: %v", in.Method, err)
	}
	signers, _, err := m.cdc.GetMsgV1Signers(msg)
	if err != nil {
		return nil, err
	}
	origin, err := pledgeway.Address("origin", in.Origin)
	if err != nil {
		return nil, err
	}
	if len(signers) != 1 || !origin.Equals(sdk.AccAddress(signers[0])) {
		return nil, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "the message of %s must be signed by %s alone", in.Method, in.Origin)
	}
	if v, ok := msg.(sdk.HasValidateBasic); ok {
		return msg, v.ValidateBasic()
	}
	return msg, nil
}

func (m messages) Validate(_ sdk.Context, in Invocation) error {
	_, err := m.message(in)
	return err
}

func (m messages) Call(ctx sdk.Context, in Invocation) ([]byte, []pledgeway.EffectRef, error) {
	msg, err := m.message(in)
	if err != nil {
		return nil, nil, err
	}
	response, err := route(ctx, m.router, msg)
	if err != nil {
		return nil, nil, err
	}
	return response.Value, []pledgeway.EffectRef{pledgeway.NewEffect(ctx, in.Binding.Handler, in.Method, in.Call)}, nil
}

// route runs a message as the application would and passes its events on.
func route(ctx sdk.Context, router MessageRouter, msg sdk.Msg) (*codectypes.Any, error) {
	h := router.Handler(msg)
	if h == nil {
		return nil, errorsmod.Wrapf(pledgeway.ErrNotAllowed, "this binary cannot run %s", sdk.MsgTypeURL(msg))
	}
	res, err := h(ctx, msg)
	if err != nil {
		return nil, err
	}
	for _, e := range res.Events {
		ctx.EventManager().EmitEvent(sdk.Event(e))
	}
	if len(res.MsgResponses) != 1 {
		return nil, errorsmod.Wrapf(pledgeway.ErrState, "%s returned %d responses", sdk.MsgTypeURL(msg), len(res.MsgResponses))
	}
	return res.MsgResponses[0], nil
}
