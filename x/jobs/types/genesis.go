package types

import (
	sdkmath "cosmossdk.io/math"

	"github.com/terra-money/core/v2/x/pledgeway"
)

// DefaultGenesis is an empty module.
func DefaultGenesis() *GenesisState { return &GenesisState{Params: DefaultParams()} }

type epochID struct {
	job   string
	epoch uint64
}

type entryID struct {
	ledger, member string
	position       int64
}

type claimID struct {
	epochID
	member string
}

// index maps records by key and refuses a key that appears twice.
func index[K comparable, V any](kind string, list []V, key func(V) K) (map[K]V, error) {
	m := make(map[K]V, len(list))
	for _, v := range list {
		k := key(v)
		if _, ok := m[k]; ok {
			return nil, invalid("%s %v appears twice", kind, k)
		}
		m[k] = v
	}
	return m, nil
}

// Validate checks every record and that the records agree with each other.
// What needs the order of a ledger's history is checked by InitGenesis.
func (g GenesisState) Validate() error {
	if err := g.Params.Validate(); err != nil {
		return err
	}
	clocks, err := index("clock", g.Clocks, func(c Clock) string { return c.Id })
	if err != nil {
		return err
	}
	for _, c := range g.Clocks {
		if err := c.Validate(Ceilings()); err != nil {
			return err
		}
	}
	ledgers, err := index("ledger", g.Ledgers, func(l Ledger) string { return l.Id })
	if err != nil {
		return err
	}
	for _, l := range g.Ledgers {
		if err := l.Validate(Ceilings()); err != nil {
			return err
		}
		if _, ok := clocks[l.Clock]; !ok {
			return invalid("ledger %s is on unknown clock %s", l.Id, l.Clock)
		}
	}
	if _, err := index("weight", g.Weights, func(w WeightEntry) entryID { return entryID{w.Ledger, w.Member, w.Position} }); err != nil {
		return err
	}
	for _, w := range g.Weights {
		if _, ok := ledgers[w.Ledger]; !ok || w.Position < 0 || w.Position >= MaxPosition {
			return invalid("a weight of %s has no ledger or position", w.Member)
		}
		if _, err := pledgeway.Address("member", w.Member); err != nil {
			return err
		}
		if err := ValidateWeight(w.Weight); err != nil {
			return err
		}
	}
	jobs, err := index("job", g.Jobs, func(j Job) string { return j.Id })
	if err != nil {
		return err
	}
	for _, j := range g.Jobs {
		c, ok := clocks[j.Terms.Clock]
		if !ok {
			return invalid("job %s is on unknown clock %s", j.Id, j.Terms.Clock)
		}
		if err := j.Validate(c, Ceilings()); err != nil {
			return err
		}
	}
	executions, err := index("execution", g.Executions, func(e Execution) epochID { return epochID{e.Job, e.Epoch} })
	if err != nil {
		return err
	}
	if err := g.validateExecutions(jobs); err != nil {
		return err
	}
	if err := g.validateBindings(jobs); err != nil {
		return err
	}
	return g.validateEffects(ledgers, executions)
}

// validateExecutions checks that every epoch before a job's next one has an
// outcome.
func (g GenesisState) validateExecutions(jobs map[string]Job) error {
	resolved := make(map[string]uint64, len(jobs))
	for _, e := range g.Executions {
		if err := e.Validate(); err != nil {
			return err
		}
		j, ok := jobs[e.Job]
		if !ok || e.Epoch < j.Terms.FirstEpoch || e.Epoch > j.NextEpoch {
			return invalid("execution %s is outside its job", OperationID(e.Job, e.Epoch))
		}
		if e.Reward != nil && !j.Terms.Reward.IsPositive() {
			return invalid("job %s has no reward", j.Id)
		}
		if e.Epoch < j.NextEpoch {
			if e.State != ExecutionState_EXECUTION_STATE_SUCCEEDED && e.State != ExecutionState_EXECUTION_STATE_MISSED {
				return invalid("epoch %s is not resolved", OperationID(e.Job, e.Epoch))
			}
			resolved[e.Job]++
			continue
		}
		begun := e.State == ExecutionState_EXECUTION_STATE_RUNNING && !j.Over()
		dropped := e.State == ExecutionState_EXECUTION_STATE_CANCELLED && j.State == JobState_JOB_STATE_CANCELLED && j.Over()
		if !begun && !dropped {
			return invalid("epoch %s cannot be resolved yet", OperationID(e.Job, e.Epoch))
		}
	}
	for _, j := range g.Jobs {
		if resolved[j.Id] != j.NextEpoch-j.Terms.FirstEpoch {
			return invalid("job %s lacks the outcome of an epoch", j.Id)
		}
	}
	return nil
}

func (g GenesisState) validateBindings(jobs map[string]Job) error {
	bindings, err := index("binding", g.Bindings, func(b Binding) string { return b.Reservation })
	if err != nil {
		return err
	}
	for _, b := range g.Bindings {
		if _, ok := jobs[b.Job]; !ok || b.Purpose != Purpose_PURPOSE_REWARD && b.Purpose != Purpose_PURPOSE_POOL {
			return invalid("reservation %s is bound to nothing", b.Reservation)
		}
	}
	for _, j := range g.Jobs {
		if r := j.RewardReservation; r != "" && bindings[r] != (Binding{Reservation: r, Job: j.Id, Purpose: Purpose_PURPOSE_REWARD}) {
			return invalid("the reward reservation of job %s is not its own", j.Id)
		}
	}
	for _, p := range g.Pools {
		if bindings[p.Reservation] != (Binding{Reservation: p.Reservation, Job: p.Job, Purpose: Purpose_PURPOSE_POOL}) {
			return invalid("the reservation of pool %s is not its job's", OperationID(p.Job, p.Epoch))
		}
	}
	return nil
}

func (g GenesisState) validateEffects(ledgers map[string]Ledger, executions map[epochID]Execution) error {
	if _, err := index("vote", g.Votes, func(v Vote) epochID { return epochID{v.Job, v.Epoch} }); err != nil {
		return err
	}
	for _, v := range g.Votes {
		want := ExecutionState_EXECUTION_STATE_SUCCEEDED
		if v.Fallback {
			want = ExecutionState_EXECUTION_STATE_MISSED
		}
		if executions[epochID{v.Job, v.Epoch}].State != want {
			return invalid("vote %s has no such epoch", OperationID(v.Job, v.Epoch))
		}
		if err := pledgeway.ValidateID(v.Choice, Ceilings().MaxIdLength); err != nil {
			return err
		}
		if err := ValidateWeight(v.Weight); err != nil {
			return err
		}
	}
	pools, err := index("pool", g.Pools, func(p Pool) epochID { return epochID{p.Job, p.Epoch} })
	if err != nil {
		return err
	}
	for _, p := range g.Pools {
		if executions[epochID{p.Job, p.Epoch}].State != ExecutionState_EXECUTION_STATE_SUCCEEDED {
			return invalid("pool %s has no such epoch", OperationID(p.Job, p.Epoch))
		}
		if _, ok := ledgers[p.Ledger]; !ok {
			return invalid("pool %s is on unknown ledger %s", OperationID(p.Job, p.Epoch), p.Ledger)
		}
		if err := ValidateWeight(p.TotalWeight); err != nil {
			return err
		}
		if p.Amount.IsNil() || p.Amount.IsNegative() || p.Amount.GT(MaxAmount) || p.Amount.IsZero() != p.TotalWeight.IsZero() || p.Amount.IsZero() && !p.Closed || p.Claimed.IsNil() {
			return invalid("pool %s has impossible amounts", OperationID(p.Job, p.Epoch))
		}
	}
	if _, err := index("claim", g.Claims, func(c Claim) claimID { return claimID{epochID{c.Job, c.Epoch}, c.Member} }); err != nil {
		return err
	}
	claimed := make(map[epochID]sdkmath.Int, len(g.Pools))
	for _, c := range g.Claims {
		id := epochID{c.Job, c.Epoch}
		if _, ok := pools[id]; !ok || c.Amount.IsNil() || !c.Amount.IsPositive() || c.Amount.GT(MaxAmount) {
			return invalid("the claim of %s has no pool or amount", c.Member)
		}
		if _, err := pledgeway.Address("member", c.Member); err != nil {
			return err
		}
		sum, ok := claimed[id]
		if !ok {
			sum = sdkmath.ZeroInt()
		}
		claimed[id] = sum.Add(c.Amount)
	}
	for _, p := range g.Pools {
		sum, ok := claimed[epochID{p.Job, p.Epoch}]
		if !ok {
			sum = sdkmath.ZeroInt()
		}
		if !sum.Equal(p.Claimed) || sum.GT(p.Amount) {
			return invalid("the claims of pool %s do not add up", OperationID(p.Job, p.Epoch))
		}
	}
	return nil
}
