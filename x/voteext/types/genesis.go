package types

import "github.com/cometbft/cometbft/crypto"

// DefaultGenesis is the state before the first extension.
func DefaultGenesis() *GenesisState { return &GenesisState{} }

// Validate checks the counters. They have no effect on what is accepted later.
func (g GenesisState) Validate() error {
	s := g.Status
	last := s.Last
	if last.SignedHeight < 0 || last.TotalPower < 0 || last.SignedPower < 0 || last.SignedPower > last.TotalPower {
		return invalid("the last tally has a negative or excessive number")
	}
	if last.AppliedHeight != 0 && last.AppliedHeight != last.SignedHeight+1 {
		return invalid("extensions signed at %d cannot have been applied at %d", last.SignedHeight, last.AppliedHeight)
	}
	if len(last.Slots) > MaxSlots {
		return invalid("the last tally has over %d slots", MaxSlots)
	}
	if s.LastBlockTime < 0 || s.LastAbsentHeight < 0 || (s.AbsentBlocks == 0) != (s.LastAbsentHeight == 0) ||
		len(s.LastAbsentProposer) != 0 && len(s.LastAbsentProposer) != crypto.AddressSize {
		return invalid("the record of absent extensions is inconsistent")
	}
	return nil
}
