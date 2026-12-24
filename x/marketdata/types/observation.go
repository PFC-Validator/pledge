package types

import (
	"slices"

	errorsmod "cosmossdk.io/errors"

	"github.com/terra-money/core/v2/x/pledgeway"
)

// fault is one thing that is wrong with a value.
type fault struct {
	status Status
	reason string
}

// Faults collects what is wrong.
type Faults []fault

// Add records a reason.
func (f *Faults) Add(status Status, reason string) { *f = append(*f, fault{status, reason}) }

// Result returns the first status in the order of the enum and every reason.
func (f Faults) Result() (Status, []string) {
	if len(f) == 0 {
		return Status_STATUS_VALID, nil
	}
	slices.SortStableFunc(f, func(a, b fault) int { return int(a.status) - int(b.status) })
	reasons := make([]string, 0, len(f))
	for _, x := range f {
		if !slices.Contains(reasons, x.reason) {
			reasons = append(reasons, x.reason)
		}
	}
	return f[0].status, reasons
}

// Usable returns ErrHeld with the reason codes unless money may move by a
// result. It is not Terminal: a later observation can end it.
func Usable(source Ref, status Status, reasons []string, shadow, simulated, allowSimulated bool) error {
	reasons = slices.Clone(reasons)
	if shadow {
		reasons = append(reasons, ReasonShadow)
	}
	if simulated && !allowSimulated {
		reasons = append(reasons, ReasonSimulated)
	}
	if status == Status_STATUS_VALID && len(reasons) == 0 {
		return nil
	}
	return pledgeway.WithReasons(errorsmod.Wrapf(pledgeway.ErrHeld, "source %s version %d may not be used: %v", source.Id, source.Version, reasons), reasons...)
}
