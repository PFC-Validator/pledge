package expected

import (
	"errors"

	sdk "github.com/cosmos/cosmos-sdk/types"

	jobs "github.com/terra-money/core/v2/x/jobs/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

const (
	// HandlerJobRun is the x/topics handler that does a job's due work. Its
	// body is a jobs.RunCommand.
	HandlerJobRun = "jobs.run"
	// HandlerJobPay is the collateral handler of the reservations that pay
	// keepers and members.
	HandlerJobPay = "jobs.pay"
	// HandlerVote and HandlerShare are job handlers x/jobs brings itself.
	HandlerVote  = "jobs.vote"
	HandlerShare = "jobs.share"
)

// JobHandler does the work of the jobs that name it. x/jobs calls it in a
// cached context with limited gas, and discards its writes when it fails. It
// must take what it does from the job and from committed state: a keeper only
// chooses when it runs.
type JobHandler interface {
	// Validate checks a new job's payload. It may claim reservations.
	Validate(ctx sdk.Context, job jobs.Job) error
	// Run does at most MaxWork units of an epoch's work. It is called again
	// with the returned cursor until it is done.
	Run(ctx sdk.Context, req JobRequest) (JobProgress, error)
	// Missed applies the fallback for an epoch that can no longer run.
	Missed(ctx sdk.Context, req JobRequest) ([]pledgeway.EffectRef, error)
	// CanRelease refuses while members may still be paid from a reservation
	// the handler claimed, although the job is over.
	CanRelease(ctx sdk.Context, job jobs.Job, reservation string) error
}

// JobRequest is one piece of work.
type JobRequest struct {
	Job   jobs.Job
	Epoch uint64
	// Cutoff is the position of the epoch's snapshot, which is final.
	Cutoff  int64
	Cursor  []byte
	MaxWork uint64
	Keeper  string
}

// JobProgress is what a call did.
type JobProgress struct {
	// Work is how many units were used, at least one.
	Work    uint64
	Done    bool
	Cursor  []byte
	Effects []pledgeway.EffectRef
}

// ErrJobProgress is what a handler that broke its bounds gets.
var ErrJobProgress = errors.New("the handler reported impossible progress")
