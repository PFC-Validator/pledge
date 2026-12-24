package types

import (
	"sort"
	"unicode/utf8"

	errorsmod "cosmossdk.io/errors"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/pledgeway"
)

// DefaultGenesis has no issuers.
func DefaultGenesis() *GenesisState { return &GenesisState{Params: DefaultParams()} }

func invalid(format string, args ...any) error {
	return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, format, args...)
}

type keyRef struct{ issuer, id string }

type sourceRef struct{ issuer, family, record string }

// source returns the identity of the outside record the statement reports.
func (s Statement) source() sourceRef {
	return sourceRef{s.Issuer, Family(s.Schema), s.SourceRecordId}
}

// Validate checks everything that does not depend on the chain the state is
// loaded into, signatures and IDs included.
func (g GenesisState) Validate() error {
	if err := g.Params.Validate(); err != nil {
		return err
	}
	limits := Ceilings()
	issuers := make(map[string]Issuer, len(g.Issuers))
	for _, i := range g.Issuers {
		if err := i.Validate(limits); err != nil {
			return errorsmod.Wrapf(err, "issuer %s", i.Id)
		}
		if _, ok := issuers[i.Id]; ok {
			return invalid("issuer %s appears twice", i.Id)
		}
		if i.RegisteredHeight < 0 {
			return invalid("issuer %s has a negative height", i.Id)
		}
		issuers[i.Id] = i
	}
	keys, err := g.validateKeys(issuers, limits)
	if err != nil {
		return err
	}
	records, err := g.validateAttestations(issuers, keys, limits)
	if err != nil {
		return err
	}
	return g.validateSweeps(keys, records)
}

func (g GenesisState) validateKeys(issuers map[string]Issuer, limits Params) (map[keyRef]IssuerKey, error) {
	keys := make(map[keyRef]IssuerKey, len(g.Keys))
	material := make(map[keyRef]bool, len(g.Keys))
	owners := make(map[string]bool, len(g.Issuers))
	for _, k := range g.Keys {
		ref := keyRef{k.Issuer, k.KeyId}
		issuer, ok := issuers[k.Issuer]
		if !ok {
			return nil, invalid("key %s belongs to the unknown issuer %s", k.KeyId, k.Issuer)
		}
		if err := k.Validate(limits); err != nil {
			return nil, errorsmod.Wrapf(err, "issuer %s", k.Issuer)
		}
		if _, ok := keys[ref]; ok {
			return nil, invalid("key %s of %s appears twice", k.KeyId, k.Issuer)
		}
		if used := (keyRef{k.Issuer, string(k.PublicKey)}); material[used] {
			return nil, invalid("issuer %s has the public key of %s under two IDs", k.Issuer, k.KeyId)
		} else {
			material[used] = true
		}
		if k.ValidFromHeight < issuer.RegisteredHeight || k.CompromisedHeight < 0 ||
			k.RetiredHeight != 0 && k.RetiredHeight < k.ValidFromHeight {
			return nil, invalid("key %s of %s has heights that cannot be", k.KeyId, k.Issuer)
		}
		keys[ref] = k
		owners[k.Issuer] = true
	}
	for _, i := range g.Issuers {
		if !owners[i.Id] {
			return nil, invalid("issuer %s has no key", i.Id)
		}
	}
	return keys, nil
}

func (g GenesisState) validateAttestations(issuers map[string]Issuer, keys map[keyRef]IssuerKey, limits Params) (map[string]Attestation, error) {
	marks := g.ExpiryMarks
	for n, m := range marks {
		if m.Height <= 0 || m.UnixTime <= 0 || n > 0 && (m.Height <= marks[n-1].Height || m.UnixTime <= marks[n-1].UnixTime) {
			return nil, invalid("expiry marks must be positive and ascending")
		}
	}
	records := make(map[string]Attestation, len(g.Attestations))
	for _, a := range g.Attestations {
		s := a.Statement
		if err := s.Validate(limits); err != nil {
			return nil, errorsmod.Wrapf(err, "attestation %s", a.Id)
		}
		id, err := s.AttestationID()
		if err != nil {
			return nil, err
		}
		if a.Id != id {
			return nil, invalid("attestation %.80q should have the ID %s", a.Id, id)
		}
		if _, ok := records[a.Id]; ok {
			return nil, invalid("attestation %s appears twice", a.Id)
		}
		issuer, ok := issuers[s.Issuer]
		if !ok || !issuer.Covers(s.Schema, s.Subject) {
			return nil, invalid("attestation %s is outside what an issuer may attest", a.Id)
		}
		key, ok := keys[keyRef{s.Issuer, s.KeyId}]
		if !ok {
			return nil, invalid("attestation %s names an unknown key", a.Id)
		}
		if err := key.Verify(s, a.Signature); err != nil {
			return nil, errorsmod.Wrapf(err, "attestation %s", a.Id)
		}
		if _, err := pledgeway.Address("submitter", a.Submitter); err != nil {
			return nil, err
		}
		// A key may be retired later in the block in which it signed.
		if a.AcceptedHeight <= 0 || a.AcceptedHeight < key.ValidFromHeight ||
			key.RetiredHeight != 0 && a.AcceptedHeight > key.RetiredHeight {
			return nil, invalid("attestation %s was accepted when its key could not sign", a.Id)
		}
		if h := s.Expires.Height; h != 0 && h <= a.AcceptedHeight || expiredBefore(marks, s.Expires.UnixTime, a.AcceptedHeight) {
			return nil, invalid("attestation %s was accepted after it expired", a.Id)
		}
		if a.RevokedHeight != 0 && a.RevokedHeight < a.AcceptedHeight || a.RevokedHeight == 0 && a.RevokeReason != "" {
			return nil, invalid("attestation %s has a revocation that cannot be", a.Id)
		}
		if err := ValidateReason(a.RevokeReason); err != nil {
			return nil, err
		}
		records[a.Id] = a
	}
	return records, g.validateCorrections(records)
}

// validateCorrections checks that the records of each source form one chain:
// one first record, one current record, and links that agree in both ways.
func (g GenesisState) validateCorrections(records map[string]Attestation) error {
	first := make(map[sourceRef]bool, len(records))
	for _, a := range g.Attestations {
		if a.CorrectedBy != "" {
			if next, ok := records[a.CorrectedBy]; !ok || next.Statement.Corrects != a.Id {
				return invalid("attestation %s is not corrected by %.80q", a.Id, a.CorrectedBy)
			}
		}
		if a.Statement.Corrects == "" {
			source := a.Statement.source()
			if first[source] {
				return errorsmod.Wrapf(pledgeway.ErrConflict, "attestation %s repeats a source record", a.Id)
			}
			first[source] = true
			continue
		}
		old, ok := records[a.Statement.Corrects]
		if !ok || old.CorrectedBy != a.Id {
			return invalid("attestation %s corrects a record that does not name it", a.Id)
		}
		if err := a.Statement.ValidateCorrection(old.Statement); err != nil {
			return errorsmod.Wrapf(err, "attestation %s", a.Id)
		}
		if a.AcceptedHeight < old.AcceptedHeight || old.RevokedHeight > a.AcceptedHeight {
			return invalid("attestation %s is older than what it corrects", a.Id)
		}
	}
	return nil
}

func (g GenesisState) validateSweeps(keys map[keyRef]IssuerKey, records map[string]Attestation) error {
	seen := make(map[keyRef]bool, len(g.KeySweeps))
	for _, s := range g.KeySweeps {
		ref := keyRef{s.Issuer, s.KeyId}
		told, ok := records[s.ToldId]
		if seen[ref] || !ok || told.AcceptedHeight != s.ToldHeight || told.Statement.Issuer != s.Issuer ||
			told.Statement.KeyId != s.KeyId || !keys[ref].Compromised(s.ToldHeight) {
			return invalid("the sweep of key %.80q of %.80q does not match its records", s.KeyId, s.Issuer)
		}
		seen[ref] = true
	}
	return nil
}

// expiredBefore reports whether the marks place the expiry at or before the
// height.
func expiredBefore(marks []ExpiryMark, unixTime, height int64) bool {
	if unixTime == 0 {
		return false
	}
	n := sort.Search(len(marks), func(n int) bool { return marks[n].UnixTime >= unixTime })
	return n < len(marks) && marks[n].Height <= height
}

// ValidateCorrection checks that the statement reports the same outside
// record, to the same audience, as the one it corrects.
func (s Statement) ValidateCorrection(old Statement) error {
	if s.source() != old.source() || s.Subject != old.Subject || s.Audience != old.Audience {
		return invalid("a correction must keep the issuer, schema family, source record, subject and audience")
	}
	return nil
}

// ValidateReason checks the text of a revocation.
func ValidateReason(reason string) error {
	if len(reason) > MaxReasonLength {
		return errorsmod.Wrapf(pledgeway.ErrLimit, "the reason is over %d bytes", MaxReasonLength)
	}
	if !utf8.ValidString(reason) {
		return invalid("the reason is not valid UTF-8")
	}
	return nil
}
