package types

// DefaultGenesis has no targets.
func DefaultGenesis() *GenesisState { return &GenesisState{Params: DefaultParams(), NextId: 1} }

// Validate checks every target, its counters and the capacity.
func (g GenesisState) Validate() error {
	if err := g.Params.Validate(); err != nil {
		return err
	}
	contracts := map[string]bool{}
	last := uint64(0)
	for _, t := range g.Targets {
		if err := t.Validate(); err != nil {
			return err
		}
		if t.Id <= last || t.Id >= g.NextId {
			return invalid("target %d is repeated, out of order or not below next_id", t.Id)
		}
		last = t.Id
		if contracts[t.Contract] {
			return invalid("contract %s has two targets", t.Contract)
		}
		contracts[t.Contract] = true
		if err := t.validateProgress(); err != nil {
			return err
		}
	}
	if g.NextId == 0 {
		return invalid("next_id must be positive")
	}
	_, err := Admit(g.Params, g.Targets)
	return err
}

func (t Target) validateProgress() error {
	if t.Enabled {
		if t.Suspended || t.ConsecutiveFailures >= t.FailureThreshold {
			return invalid("target %d is enabled after too many failures", t.Id)
		}
		if t.NextHeight < t.AnchorHeight || t.NextHeight != t.DueAfter(t.NextHeight-1) {
			return invalid("height %d is not on the schedule of target %d", t.NextHeight, t.Id)
		}
	} else if t.NextHeight != 0 {
		return invalid("target %d is disabled and has a next height", t.Id)
	}
	if t.Suspended && t.ConsecutiveFailures == 0 {
		return invalid("target %d is suspended without a failure", t.Id)
	}
	ticked := t.Successes > 0 || t.Failures > 0
	if t.LastHeight < 0 || ticked != (t.LastHeight > 0) || ticked != (t.LastResult != Result_RESULT_UNSPECIFIED) ||
		uint64(t.ConsecutiveFailures) > t.Failures || Result_name[int32(t.LastResult)] == "" {
		return invalid("the results of target %d are inconsistent", t.Id)
	}
	return nil
}
