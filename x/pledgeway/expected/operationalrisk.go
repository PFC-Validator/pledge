package expected

import (
	sdk "github.com/cosmos/cosmos-sdk/types"

	operationalrisk "github.com/terra-money/core/v2/x/operationalrisk/types"
)

// OperationalRisk is one module's handle on x/operationalrisk. The keeper
// makes it for a named module, so a request never says who is calling.
//
// A scope that nobody registered restricts nothing: every method then
// succeeds and does nothing, and the returned operation has no ID.
//
// A refusal is pledgeway.ErrHeld with the reasons. It is never Terminal,
// because a scope can recover while work is queued. A conflicting reuse of an
// operation ID is Terminal.
type OperationalRisk interface {
	// Check answers whether an effect would pass and changes nothing.
	Check(ctx sdk.Context, req operationalrisk.Request) (operationalrisk.Decision, error)
	// AuthorizeAndConsume checks an effect of this transaction and charges its
	// budgets. Call it before the effect. If the effect fails, return the
	// error or drop the cached context, and the charge is gone too. When
	// replayed is true the effect has already happened: do not repeat it.
	AuthorizeAndConsume(ctx sdk.Context, req operationalrisk.Request) (op operationalrisk.Operation, replayed bool, err error)
	// Record charges the whole of an effect that has to happen whatever the
	// scope says. Neither its state nor a lack of capacity refuses it, and what
	// is used can then be more than the capacity. Budget triggers count it like
	// any other charge. A malformed request, an unknown action or measure, and a
	// caller that is not the scope's handler are still errors. No message does
	// this. Whether the state allows the effect is for the caller to ask.
	Record(ctx sdk.Context, req operationalrisk.Request) (op operationalrisk.Operation, replayed bool, err error)
	// ReserveRisk checks an effect whose outcome comes later and holds its
	// capacity. Call it before anything irreversible is submitted. When
	// replayed is true, look the original submission up and do not send again.
	ReserveRisk(ctx sdk.Context, req operationalrisk.Request) (op operationalrisk.Operation, replayed bool, err error)
	// CommitRisk and ReleaseRisk end a reservation, once. The caller has
	// authenticated the outcome. No restriction and no lack of capacity stops
	// them. For an operation that was never reserved, for example because the
	// scope was registered later, they return pledgeway.ErrNotFound.
	CommitRisk(ctx sdk.Context, s operationalrisk.Settlement) (op operationalrisk.Operation, replayed bool, err error)
	ReleaseRisk(ctx sdk.Context, s operationalrisk.Settlement) (op operationalrisk.Operation, replayed bool, err error)
	// Observe submits a signal this module produces, and records any trip that
	// follows. Call it where the transaction succeeds and moves no money: a
	// trip written before a returned error is lost.
	Observe(ctx sdk.Context, scope string, o operationalrisk.Observation) (operationalrisk.SignalOutcome, error)
	// Reconcile records a reconciled snapshot, when this module is the scope's
	// reconciler. open is how many operations it lists as outstanding.
	Reconcile(ctx sdk.Context, scope string, commitment []byte, snapshotHeight int64, open uint64) error
}
