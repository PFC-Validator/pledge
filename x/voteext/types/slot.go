package types

import sdk "github.com/cosmos/cosmos-sdk/types"

// Slot numbers. They are fixed for ever, because they are signed.
const (
	SlotPrices     uint32 = 1
	SlotWallets    uint32 = 2
	SlotRandomness uint32 = 3
)

// Slot is one module's part of the vote extension.
type Slot interface {
	Info() SlotInfo
	// Extend returns this validator's data for the precommit at the context's
	// height, or nothing to abstain. The context reads the state committed
	// before that height, and its block time is the proposed block's. Extend
	// may use what a background reader has already cached. It must not wait
	// for anything, and it must not read a clock.
	Extend(ctx sdk.Context) ([]byte, error)
	// Apply uses the data that validators signed at the previous height. The
	// data is untrusted: only its size and its signature were checked. Apply
	// runs in every node, so it must be deterministic and use only the context
	// and the votes. An error drops its writes and events, and the block goes
	// on.
	Apply(ctx sdk.Context, votes Votes) error
}

// Votes is what one slot received from one height.
type Votes struct {
	// Height is the height the data was signed at.
	Height int64
	// TotalPower is the power of the whole validator set at that height,
	// including validators that were absent or sent nothing.
	TotalPower int64
	// Votes has at most one entry for each validator, in the order of the
	// validator set. Validators without data for the slot are left out.
	Votes []Vote
}

// Vote is one validator's data for one slot.
type Vote struct {
	// Validator is the consensus address.
	Validator []byte
	Power     int64
	Data      []byte
}

// Quorum reports whether power is more than two thirds of the total. CometBFT
// keeps the total below an eighth of the int64 range, so this cannot overflow.
func (v Votes) Quorum(power int64) bool { return power*3 > v.TotalPower*2 }
