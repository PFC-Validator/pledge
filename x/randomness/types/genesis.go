package types

import (
	"bytes"
	"slices"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/randomness/beacon"
)

// DefaultGenesis has no epoch, so every request fails until governance
// registers one.
func DefaultGenesis() *GenesisState { return &GenesisState{Params: DefaultParams()} }

type roundKey struct{ epoch, round uint64 }

// Validate checks that the records agree with each other. Verify also checks
// the signatures and needs the chain for that.
func (g GenesisState) Validate() error {
	if err := g.Params.Validate(); err != nil {
		return err
	}
	for i, e := range g.Epochs {
		if err := e.Key.Validate(); err != nil {
			return err
		}
		if e.RoundInterval == 0 || !bytes.Equal(e.KeyId, e.Key.ID()) {
			return invalid("epoch %d has no interval or another key ID than its key gives", e.Number)
		}
		if i == 0 && e.Number != 1 {
			return invalid("the first epoch is 1")
		}
		if i > 0 {
			if err := e.Follows(g.Epochs[i-1]); err != nil {
				return err
			}
		}
	}
	rounds := map[roundKey]Round{}
	pending := 0
	for i, r := range g.Rounds {
		if i > 0 && !before(g.Rounds[i-1].Epoch, g.Rounds[i-1].Number, r.Epoch, r.Number) {
			return invalid("round %d/%d is repeated or out of order", r.Epoch, r.Number)
		}
		if err := g.validateRound(r); err != nil {
			return err
		}
		if r.Status == RoundStatus_ROUND_STATUS_PENDING {
			pending++
		}
		rounds[roundKey{r.Epoch, r.Number}] = r
	}
	if pending > maxPendingRounds {
		return invalid("over %d rounds are pending", maxPendingRounds)
	}
	if err := g.validateShares(rounds); err != nil {
		return err
	}
	if err := g.validateMonths(); err != nil {
		return err
	}
	return g.validateDraws(rounds)
}

func (g GenesisState) validateRound(r Round) error {
	if r.Epoch == 0 || r.Epoch > uint64(len(g.Epochs)) {
		return invalid("round %d/%d has no epoch", r.Epoch, r.Number)
	}
	e := g.Epochs[r.Epoch-1]
	cutoff, ok := e.Cutoff(r.Number)
	if !ok || cutoff != r.CutoffHeight || !bytes.Equal(r.KeyId, e.KeyId) {
		return invalid("round %d/%d has another cutoff or key than its epoch", r.Epoch, r.Number)
	}
	if r.Epoch < uint64(len(g.Epochs)) && cutoff > g.Epochs[r.Epoch].ActivationHeight {
		return invalid("round %d/%d is after the end of its epoch", r.Epoch, r.Number)
	}
	resolved := r.ResolvedHeight > r.CutoffHeight
	switch r.Status {
	case RoundStatus_ROUND_STATUS_PENDING:
		if r.ResolvedHeight == 0 && len(r.Signature) == 0 && len(r.Output) == 0 && len(r.Contributors) == 0 && r.Reason == "" {
			return nil
		}
	case RoundStatus_ROUND_STATUS_READY:
		holds := func(index uint32) bool {
			return slices.ContainsFunc(e.Participants, func(p Participant) bool { return p.Index == index })
		}
		ascending := true
		for i, index := range r.Contributors {
			ascending = ascending && holds(index) && (i == 0 || index > r.Contributors[i-1])
		}
		if resolved && len(r.Signature) == beacon.SignatureSize && bytes.Equal(r.Output, beacon.Output(r.Signature)) &&
			len(r.Contributors) == int(e.Key.Threshold) && ascending && r.Reason == "" {
			return nil
		}
	case RoundStatus_ROUND_STATUS_UNAVAILABLE:
		if resolved && len(r.Signature) == 0 && len(r.Output) == 0 && len(r.Contributors) == 0 && r.Reason != "" && len(r.Reason) <= MaxReasonLength {
			return nil
		}
	}
	return invalid("round %d/%d has fields that do not fit its status", r.Epoch, r.Number)
}

func (g GenesisState) validateShares(rounds map[roundKey]Round) error {
	count := uint32(0)
	for i, s := range g.Shares {
		same := false
		if i > 0 {
			last := g.Shares[i-1]
			same = last.Epoch == s.Epoch && last.Round == s.Round
			if !before(last.Epoch, last.Round, s.Epoch, s.Round) && !(same && last.Index < s.Index) {
				return invalid("share %d of round %d/%d is repeated or out of order", s.Index, s.Epoch, s.Round)
			}
		}
		if rounds[roundKey{s.Epoch, s.Round}].Status != RoundStatus_ROUND_STATUS_PENDING {
			return invalid("share %d is for round %d/%d, which is not pending", s.Index, s.Epoch, s.Round)
		}
		if count++; !same {
			count = 1
		}
		// The share that reaches the threshold resolves the round.
		if count >= g.Epochs[s.Epoch-1].Key.Threshold {
			return invalid("round %d/%d is pending with enough shares", s.Epoch, s.Round)
		}
	}
	return nil
}

func (g GenesisState) validateMonths() error {
	for i, m := range g.Months {
		if ValidatePeriod(m.Period) != nil || m.FirstHeight < 0 {
			return invalid("%.20q is not a month or starts at a negative height", m.Period)
		}
		if i > 0 && (m.Period <= g.Months[i-1].Period || m.FirstHeight <= g.Months[i-1].FirstHeight) {
			return invalid("month %s is out of order", m.Period)
		}
	}
	return nil
}

func (g GenesisState) validateDraws(rounds map[roundKey]Round) error {
	draws, used := map[string]Draw{}, map[roundKey]bool{}
	for i, d := range g.Draws {
		q := d.Request
		if _, _, err := ValidateDraw(q.Draw, maxIDLength); err != nil {
			return err
		}
		if i > 0 && q.Draw <= g.Draws[i-1].Request.Draw {
			return invalid("draw %s is repeated or out of order", q.Draw)
		}
		if err := ValidateInput(q.InputCommitment, q.SamplingRule); err != nil {
			return err
		}
		if _, err := pledgeway.Address("requester", d.Requester); err != nil {
			return err
		}
		key := roundKey{q.Epoch, q.Round}
		r, ok := rounds[key]
		if !ok || q.CutoffHeight != r.CutoffHeight || !bytes.Equal(q.KeyId, r.KeyId) {
			return invalid("draw %s does not match its round", q.Draw)
		}
		e := g.Epochs[q.Epoch-1]
		if d.Height < e.ActivationHeight || d.Height >= q.CutoffHeight || e.NextRound(d.Height) != q.Round || len(d.Digest) != beacon.HashSize {
			return invalid("draw %s has a height outside its round or no digest", q.Draw)
		}
		draws[q.Draw], used[key] = d, true
	}
	if len(used) != len(rounds) {
		return invalid("there is a round that no draw asked for")
	}
	audited := map[string]string{}
	for i, a := range g.Audits {
		d, ok := draws[a.Draw]
		if !ok || i > 0 && a.Draw <= g.Audits[i-1].Draw {
			return invalid("audit %.80q has no draw, is repeated or out of order", a.Draw)
		}
		if err := a.Population.ValidateShape(maxPopulation); err != nil {
			return err
		}
		_, name, _ := pledgeway.ParseRef(a.Draw, maxIDLength)
		if name != AuditName(a.Population.Period, a.Population.Subject) || ValidatePeriod(a.Population.Period) != nil ||
			a.Population.EligibilityHeight != d.Height || d.Request.SamplingRule != beacon.SamplingRule ||
			!bytes.Equal(a.Population.Commitment(), d.Request.InputCommitment) {
			return invalid("the population of %s is not the one its draw committed", a.Draw)
		}
		for _, id := range a.Population.Members {
			if other, ok := audited[id]; ok {
				return invalid("obligation %s is in audits %s and %s", id, other, a.Draw)
			}
			audited[id] = a.Draw
		}
		delete(draws, a.Draw)
	}
	for _, d := range g.Draws {
		_, name, _ := pledgeway.ParseRef(d.Request.Draw, maxIDLength)
		if _, left := draws[d.Request.Draw]; left && IsAudit(name) {
			return invalid("audit %s has no population", d.Request.Draw)
		}
	}
	return nil
}

// Verify checks the whole state for a chain that starts at a height,
// signatures included.
func (g GenesisState) Verify(chainID string, height int64) error {
	if err := g.Validate(); err != nil {
		return err
	}
	for _, e := range g.Epochs {
		want, err := e.Assign(chainID)
		if err != nil {
			return err
		}
		if !bytes.Equal(encode(&want), encode(&e)) {
			return invalid("epoch %d has other public shares than its key gives", e.Number)
		}
		if e.RegisteredHeight < 0 || e.RegisteredHeight > height || e.RegisteredHeight >= e.ActivationHeight {
			return invalid("epoch %d was registered at an impossible height", e.Number)
		}
	}
	for _, r := range g.Rounds {
		if r.ResolvedHeight > height {
			return invalid("round %d/%d is from height %d, so the chain cannot start at %d", r.Epoch, r.Number, r.ResolvedHeight, height)
		}
		if r.Status == RoundStatus_ROUND_STATUS_READY {
			if err := beacon.Verify(g.Epochs[r.Epoch-1].Key.Public(), r.Message(chainID), r.Signature); err != nil {
				return invalid("the signature of round %d/%d is not valid: %v", r.Epoch, r.Number, err)
			}
		}
	}
	for _, s := range g.Shares {
		e := g.Epochs[s.Epoch-1]
		i := slices.IndexFunc(e.Participants, func(p Participant) bool { return p.Index == s.Index })
		if i < 0 {
			return invalid("nobody holds index %d of epoch %d", s.Index, s.Epoch)
		}
		message := RoundMessage{ChainId: chainID, Epoch: s.Epoch, KeyId: e.KeyId, Round: s.Round}.SignBytes()
		if err := beacon.Verify(e.Participants[i].PublicShare, message, s.Signature); err != nil {
			return invalid("share %d of round %d/%d is not valid: %v", s.Index, s.Epoch, s.Round, err)
		}
	}
	if n := len(g.Months); n > 0 && g.Months[n-1].FirstHeight > height {
		return invalid("month %s starts at a future height", g.Months[n-1].Period)
	}
	for _, d := range g.Draws {
		if d.Request.ChainId != chainID || d.Height > height {
			return invalid("draw %s is from another chain or a future height", d.Request.Draw)
		}
	}
	return nil
}

func encode(m interface{ Marshal() ([]byte, error) }) []byte {
	b, err := m.Marshal()
	if err != nil {
		panic(err)
	}
	return b
}
