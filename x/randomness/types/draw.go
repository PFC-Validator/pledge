package types

import (
	"bytes"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/randomness/beacon"
)

// AuditPrefix starts the names of the draws CommitAudit makes.
const AuditPrefix = "audit."

var periodPattern = regexp.MustCompile(`^[0-9]{4}-(0[1-9]|1[0-2])$`)

// AuditName returns the name, without its namespace, of the one audit of a
// funder in a month.
func AuditName(period, funder string) string { return AuditPrefix + period + "." + funder }

// Commitment returns the hash that ties a draw's seed to its whole request.
func (r DrawRequest) Commitment() []byte { return digest(pledgeway.RandomnessRequestDomain, &r) }

// Commitment returns the input commitment of a population.
func (p Population) Commitment() []byte { return digest(pledgeway.RandomnessPopulationDomain, &p) }

// ValidateShape checks what makes a population's commitment and sample
// unambiguous. The callers check who the members are.
func (p Population) ValidateShape(max uint32) error {
	if len(p.Members) == 0 || len(p.Members) > int(max) {
		return invalid("a population has from 1 to %d members, not %d", max, len(p.Members))
	}
	if int(p.Count) != len(p.Members) {
		return invalid("the population has %d members and says %d", len(p.Members), p.Count)
	}
	if p.SampleSize == 0 || p.SampleSize > p.Count {
		return invalid("the sample size must be from 1 to %d", p.Count)
	}
	for i, m := range p.Members {
		if m == "" || i > 0 && m <= p.Members[i-1] {
			return invalid("member %.80q is empty, repeated or out of order", m)
		}
	}
	return nil
}

// PeriodOf returns the calendar month of a block time.
func PeriodOf(t time.Time) string { return t.UTC().Format("2006-01") }

// ValidatePeriod checks a calendar month.
func ValidatePeriod(period string) error {
	if !periodPattern.MatchString(period) {
		return invalid("period %.20q must be a month, YYYY-MM", period)
	}
	return nil
}

// Sample returns the members that a seed selects, in the order of drawing.
func (p Population) Sample(seed []byte) ([]string, error) {
	positions, err := beacon.Sample(seed, uint32(len(p.Members)), p.SampleSize)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(positions))
	for i, at := range positions {
		out[i] = p.Members[at]
	}
	return out, nil
}

// ValidateInput checks a draw's commitment and rule.
func ValidateInput(commitment []byte, rule uint32) error {
	if len(commitment) != beacon.HashSize {
		return invalid("the input commitment must have %d bytes", beacon.HashSize)
	}
	if rule != 0 && rule != beacon.SamplingRule {
		return invalid("sampling rule %d is not known", rule)
	}
	return nil
}

// ValidateDraw checks a draw ID and returns its namespace and name.
func ValidateDraw(draw string, max uint32) (namespace, name string, err error) {
	namespace, name, err = pledgeway.ParseRef(draw, max)
	if err == nil && len(draw) > int(max) {
		err = invalid("a draw ID has at most %d characters", max)
	}
	return namespace, name, err
}

// IsAudit reports whether a draw's name belongs to CommitAudit.
func IsAudit(name string) bool { return strings.HasPrefix(name, AuditPrefix) }

// Verify checks a proof against a group public key that the caller knows from
// elsewhere, and returns the proof with its output, seed and sample as
// computed here. A value the proof brought along must be the same.
//
// A proof shows that the committee signed this round, and that the seed and the
// sample follow from that and from the request. It does not show at which
// height the chain accepted the request, or that the population was complete.
func (p DrawProof) Verify(groupKey []byte) (DrawProof, error) {
	if err := p.Key.Validate(); err != nil {
		return p, err
	}
	if !bytes.Equal(p.Key.Public(), groupKey) {
		return p, invalid("the proof is for the group public key %x", p.Key.Public())
	}
	if !bytes.Equal(p.Request.KeyId, p.Key.ID()) {
		return p, invalid("the request names another key than the proof")
	}
	if err := ValidateInput(p.Request.InputCommitment, p.Request.SamplingRule); err != nil {
		return p, err
	}
	message := RoundMessage{ChainId: p.Request.ChainId, Epoch: p.Request.Epoch, KeyId: p.Request.KeyId, Round: p.Request.Round}
	if err := beacon.Verify(groupKey, message.SignBytes(), p.Signature); err != nil {
		return p, invalid("the group signature is not valid: %v", err)
	}
	output := beacon.Output(p.Signature)
	seed := beacon.Seed(output, p.Request.Commitment())
	if len(p.Output) > 0 && !bytes.Equal(p.Output, output) || len(p.Seed) > 0 && !bytes.Equal(p.Seed, seed) {
		return p, invalid("the proof brings another output or seed than its signature gives")
	}
	p.Output, p.Seed = output, seed
	if p.Population == nil {
		if len(p.Sample) > 0 {
			return p, invalid("the proof has a sample and no population")
		}
		return p, nil
	}
	if p.Request.SamplingRule != beacon.SamplingRule {
		return p, invalid("the request has no sampling rule")
	}
	if err := p.Population.ValidateShape(maxPopulation); err != nil {
		return p, err
	}
	if !bytes.Equal(p.Population.Commitment(), p.Request.InputCommitment) {
		return p, invalid("the population is not the one that was committed")
	}
	sample, err := p.Population.Sample(seed)
	if err != nil {
		return p, err
	}
	if len(p.Sample) > 0 && !slices.Equal(p.Sample, sample) {
		return p, invalid("the proof brings another sample than its seed gives")
	}
	p.Sample = sample
	return p, nil
}
