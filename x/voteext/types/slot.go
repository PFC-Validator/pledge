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
	// Apply uses the data that validators signed at the previous height. It also
	// runs without votes when the proposer left them out. The
	// data is untrusted: only its size and its signature were checked. Apply
	// runs in every node, so it must be deterministic and use only the context
	// and the votes. An error drops its writes and events, and the block goes
	// on.
	Apply(ctx sdk.Context, votes Votes) error
}

// Carrier is a slot that also takes data from the proposer of a block. A vote
// extension is too small for a long list, so validators first agree on its
// hash, and any proposer that has it brings the rest.
type Carrier interface {
	Slot
	// Carry returns up to limit bytes that the state asks for, or nothing. Only
	// a proposer calls it, on the state the block builds on. Like Extend, it
	// must neither wait nor read a clock.
	Carry(ctx sdk.Context, limit int) ([]byte, error)
	// CheckPayload refuses everything but what validators agreed on before. It
	// decides whether validators accept a block, so it must be deterministic,
	// and its cost must have a bound for any data.
	CheckPayload(ctx sdk.Context, data []byte) error
	// ApplyPayload uses data that passed CheckPayload. An upgrade in the same
	// block may have changed the state since, so it checks again.
	ApplyPayload(ctx sdk.Context, data []byte) error
}

// Votes is what one slot received from one height.
type Votes struct {
	// Height is the height the data was signed at.
	Height int64
	// SignedTime is the time of the block at that height, in Unix seconds. It
	// is zero for the first height with extensions.
	SignedTime int64
	// TotalPower is the power of the whole validator set at that height,
	// including validators that were absent or sent nothing.
	TotalPower int64
	// Unseen is the power of the validators whose extensions the block may hide.
	// It leaves out a missing validator that is known to be absent, because
	// proposers with more than a third of the power did not show its vote either.
	// A block that shows no more than two thirds surely hides votes, so there it
	// is all that is missing.
	Unseen int64
	// Proposer is the consensus address of the block's proposer, and Validators
	// the whole validator set at that height. Together they let a module tell
	// what one proposer does from what most of them see.
	Proposer   []byte
	Validators []Validator
	// Votes has at most one entry for each validator, in the order of the
	// validator set. Validators without data for the slot are left out.
	Votes []Vote
}

// Validator is a member of the validator set.
type Validator struct {
	// Address is the consensus address.
	Address []byte
	Power   int64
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

// Possible reports whether more than two thirds may have said what validators
// with this much power are seen to say, if every unseen one said it too. A
// proposer that hides votes makes this true. So do validators that are offline,
// when nearly two thirds of the power is seen to say it, and a block does not
// show which of the two it was.
func (v Votes) Possible(power int64) bool { return v.TotalPower == 0 || v.Quorum(power+v.Unseen) }
