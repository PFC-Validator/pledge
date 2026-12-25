// Package types holds the dispatch module's state, messages and limits.
package types

import (
	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/address"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
)

const (
	// ModuleName names the module and its store. It has no module account and
	// never holds coins.
	ModuleName = "dispatch"
	StoreKey   = ModuleName

	// HandlerCall is the x/topics handler that delivers a call. Its body is a
	// DeliverCall.
	HandlerCall = "dispatch.call"
	// HandlerReply is the x/topics handler that delivers a result to the
	// origin. Its body is a DeliverResult.
	HandlerReply = "dispatch.reply"
	// HandlerVersion is the version of both.
	HandlerVersion = 1

	// ActionCall is the action a policy can grant, budget and pause in the
	// scope of a target binding. Its amount is the call's gas limit, in
	// GasDenom.
	ActionCall = "dispatch.call"
	GasDenom   = "dispatch/gas"

	// EffectCall and EffectReply are the kinds of effect.
	EffectCall  = "call"
	EffectReply = "reply"

	// ReplyVersion is the version of the reply a contract gets.
	ReplyVersion = 1
	// MaxErrorBytes bounds a recorded error.
	MaxErrorBytes = 256
	// MaxMethodLength bounds a method name.
	MaxMethodLength = 64
	// HashSize is the length of a SHA-256.
	HashSize = 32
)

var (
	ParamsKey     = collections.NewPrefix(1)
	BindingsKey   = collections.NewPrefix(2)
	CallsKey      = collections.NewPrefix(3)
	ByOriginKey   = collections.NewPrefix(4)
	OperationsKey = collections.NewPrefix(5)
)

// Event types.
const (
	EventBindingRegistered   = "BindingRegistered"
	EventBindingAccepted     = "BindingAccepted"
	EventBindingDisabled     = "BindingDisabled"
	EventCallQueued          = "CallQueued"
	EventCallCancelled       = "CallCancelled"
	EventDestinationResolved = "DestinationResolved"
	EventReplyQueued         = "ReplyQueued"
	EventReplyDelivered      = "ReplyDelivered"
)

// Caller is the address a contract sees as the sender of an origin's calls.
// It has no key and depends on nothing but the origin's verified address. It
// is never the origin's own address, so that a contract cannot mistake a
// delivered call for a transaction the origin signed.
func Caller(runtime Runtime, origin string) sdk.AccAddress {
	return address.Module(ModuleName, []byte("caller/"+runtime.String()+"/"+origin))
}

// Replier is the sender of every reply, and the publisher of reply commands.
func Replier() sdk.AccAddress { return authtypes.NewModuleAddress(ModuleName) }
