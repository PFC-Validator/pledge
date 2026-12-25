package keeper

import (
	errorsmod "cosmossdk.io/errors"
	"github.com/cosmos/cosmos-sdk/baseapp"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/dispatch/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// Runtime carries deliveries into one kind of execution. The keeper owns
// every record and rule. A runtime only finds the target and runs it.
type Runtime interface {
	// Info describes the runtime to a client.
	Info() types.RuntimeInfo
	// Accept checks that the binding's target exists and that signer speaks
	// for it, and returns its code. It is pledgeway.ErrUnauthorized for
	// anybody else.
	Accept(ctx sdk.Context, b types.Binding, signer string) (code uint64, err error)
	// Check returns why an accepted binding cannot be used now.
	Check(ctx sdk.Context, b types.Binding) error
	// Validate checks a call's arguments before the call is recorded.
	Validate(ctx sdk.Context, in Invocation) error
	// Invoke runs the method in a cached context with its own gas meter. The
	// caller keeps the writes only without an error.
	Invoke(ctx sdk.Context, in Invocation) (result []byte, effects []pledgeway.EffectRef, err error)
}

// Invocation is one delivery.
type Invocation struct {
	Binding types.Binding
	Call    string
	// OriginRuntime and Origin are the verified origin of a call.
	OriginRuntime types.Runtime
	Origin        string
	Method        string
	Args          []byte
	// Reply marks a result on its way back.
	Reply bool
}

// MessageRouter finds the handler of a message. The application passes the
// router it gives to its contracts, so that the same guards apply.
type MessageRouter interface {
	Handler(msg sdk.Msg) baseapp.MsgServiceHandler
}

// unavailable is a runtime that this binary does not have. It refuses all
// work, so a call can never look sent when nothing could receive it.
type unavailable struct {
	runtime types.Runtime
	why     string
}

func (u unavailable) refuse() error {
	return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "%s: %s", u.runtime, u.why)
}

func (u unavailable) Info() types.RuntimeInfo {
	return types.RuntimeInfo{Runtime: u.runtime, Unavailable: u.why}
}
func (u unavailable) Accept(sdk.Context, types.Binding, string) (uint64, error) {
	return 0, u.refuse()
}
func (u unavailable) Check(sdk.Context, types.Binding) error { return u.refuse() }
func (u unavailable) Validate(sdk.Context, Invocation) error { return u.refuse() }
func (u unavailable) Invoke(sdk.Context, Invocation) ([]byte, []pledgeway.EffectRef, error) {
	return nil, nil, u.refuse()
}
