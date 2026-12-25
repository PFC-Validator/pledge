package types

import (
	"bytes"
	"slices"

	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/routes/cctp"
)

// DefaultParams returns the starting limits. The simulation is not set up.
func DefaultParams() Params {
	return Params{MaxIdLength: 64, MaxListLength: 32, MaxPageSize: 100, MaxSamples: 100, ChecksPerBlock: 100, MaxSampleAgeBlocks: 100}
}

// Ceilings are the highest limits governance can set. Genesis is checked
// against them and not against the current parameters, because a record
// accepted before a limit was lowered must still import.
func Ceilings() Params {
	return Params{MaxIdLength: 100, MaxListLength: 256, MaxPageSize: 1_000, MaxSamples: 1_000, ChecksPerBlock: 10_000, MaxSampleAgeBlocks: 100_000}
}

// Validate checks every limit for a usable range.
func (p Params) Validate() error {
	c := Ceilings()
	for _, l := range []struct {
		name       string
		value, max uint64
	}{
		{"max_id_length", uint64(p.MaxIdLength), uint64(c.MaxIdLength)},
		{"max_list_length", uint64(p.MaxListLength), uint64(c.MaxListLength)},
		{"max_page_size", uint64(p.MaxPageSize), uint64(c.MaxPageSize)},
		{"max_samples", uint64(p.MaxSamples), uint64(c.MaxSamples)},
		{"checks_per_block", uint64(p.ChecksPerBlock), uint64(c.ChecksPerBlock)},
		{"max_sample_age_blocks", p.MaxSampleAgeBlocks, c.MaxSampleAgeBlocks},
	} {
		if l.value == 0 || l.value > l.max {
			return invalid("%s must be between 1 and %d", l.name, l.max)
		}
	}
	if p.SimulatedCctp != nil {
		return p.SimulatedCctp.validate(int(c.MaxListLength))
	}
	return nil
}

func (s SimulatedCCTP) validate(limit int) error {
	if len(s.Attesters) > limit || len(s.Tokens) > limit {
		return invalid("the simulated CCTP has at most %d attesters and tokens", limit)
	}
	if s.Threshold == 0 || uint64(s.Threshold) > uint64(len(s.Attesters)) {
		return invalid("the simulated CCTP needs a threshold between 1 and its %d attesters", len(s.Attesters))
	}
	for i, a := range s.Attesters {
		if len(a) != cctp.AddressLength {
			return invalid("an attester is an address of %d bytes", cctp.AddressLength)
		}
		if slices.ContainsFunc(s.Attesters[:i], func(b []byte) bool { return bytes.Equal(a, b) }) {
			return invalid("attester %x is listed twice", a)
		}
	}
	for i, t := range s.Tokens {
		if len(t.BurnToken) != WordLength {
			return invalid("a burn token has %d bytes", WordLength)
		}
		if err := sdk.ValidateDenom(t.Denom); err != nil {
			return invalid("%v", err)
		}
		if t.SourceDomain == s.Domain {
			return invalid("domain %d cannot burn for itself", s.Domain)
		}
		if slices.ContainsFunc(s.Tokens[:i], func(o SimulatedToken) bool {
			return o.SourceDomain == t.SourceDomain && bytes.Equal(o.BurnToken, t.BurnToken)
		}) {
			return invalid("token %x of domain %d is listed twice", t.BurnToken, t.SourceDomain)
		}
	}
	return nil
}
