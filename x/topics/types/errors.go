package types

import errorsmod "cosmossdk.io/errors"

// ErrHandlerPanic is what a contained handler panic is recorded as.
var ErrHandlerPanic = errorsmod.Register(ModuleName, 2, "the handler panicked")
