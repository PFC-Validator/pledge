package types

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"regexp"
	"slices"
	"strings"

	errorsmod "cosmossdk.io/errors"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/pledgeway"
	policy "github.com/terra-money/core/v2/x/policy/types"
)

// Fixed limits.
const (
	MaxSources   = 8
	MaxSlotBytes = 2048
	SlotVersion  = 1
	// MaxPayloadChanges bounds the changes that one block takes from batches.
	MaxPayloadChanges = 2048

	// changeVoteSchema is the version of ChangeVote.
	changeVoteSchema = 1

	maxSourceID   = 64
	maxParser     = 64
	maxNetworks   = 8
	maxCategories = 32
	maxLabel      = 64
	maxAddress    = 64
	maxChanges    = 32
	maxListed     = 20_000
	maxBatch      = 2 * maxListed
	chunkChanges  = 128
	maxBlocks     = 1 << 24
	maxSeconds    = 1 << 24

	defaultStaleSeconds = 3600
	minStaleSeconds     = 30

	ceilPageSize = 1000
)

func invalid(format string, args ...any) error {
	return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, format, args...)
}

var networkPattern = regexp.MustCompile(`^[-a-z0-9]{3,8}:[-_a-zA-Z0-9]{1,32}$`)

// DefaultParams answer nothing for x/policy until a local network is set.
func DefaultParams() Params {
	return Params{MaxChanges: 16, MaxListed: 10_000, HistoryBlocks: 100_000, MaxPageSize: 100}
}

// Validate checks the limits.
func (p Params) Validate() error {
	if p.LocalNetwork != "" && !networkPattern.MatchString(p.LocalNetwork) {
		return invalid("local_network %.80q is not a CAIP-2 network ID", p.LocalNetwork)
	}
	if p.HistoryBlocks == 0 || p.HistoryBlocks > maxBlocks {
		return invalid("history_blocks must be 1 to %d", maxBlocks)
	}
	for _, l := range []struct {
		name       string
		value, max uint32
	}{
		{"max_changes", p.MaxChanges, maxChanges}, {"max_listed", p.MaxListed, maxListed}, {"max_page_size", p.MaxPageSize, ceilPageSize},
	} {
		if l.value == 0 || l.value > l.max {
			return invalid("%s must be 1 to %d", l.name, l.max)
		}
	}
	return nil
}

// Validate checks a source's configuration.
func (s Source) Validate() error {
	if len(s.Id) > maxSourceID {
		return invalid("source ID %.80q is over %d characters", s.Id, maxSourceID)
	}
	if _, _, err := pledgeway.ParseRef(s.Id, maxSourceID); err != nil {
		return err
	}
	if s.Version == 0 || s.ActivationHeight < 0 || s.Parser == "" || len(s.Parser) > maxParser {
		return invalid("source %s needs a version, a parser of at most %d characters and no negative height", s.Id, maxParser)
	}
	if len(s.Networks) == 0 || len(s.Networks) > maxNetworks {
		return invalid("source %s needs 1 to %d networks", s.Id, maxNetworks)
	}
	for i, n := range s.Networks {
		if !networkPattern.MatchString(n) || slices.Contains(s.Networks[:i], n) {
			return invalid("network %.80q of source %s is repeated or not a CAIP-2 network ID", n, s.Id)
		}
	}
	if len(s.Verdicts) > maxCategories {
		return invalid("source %s has over %d verdicts", s.Id, maxCategories)
	}
	for i, v := range s.Verdicts {
		if err := pledgeway.ValidateID(v.Category, maxLabel); err != nil {
			return err
		}
		if v.Verdict != policy.Verdict_VERDICT_BLOCK && v.Verdict != policy.Verdict_VERDICT_REVIEW ||
			slices.ContainsFunc(s.Verdicts[:i], func(o CategoryVerdict) bool { return o.Category == v.Category }) {
			return invalid("category %s of source %s is repeated or has no verdict", v.Category, s.Id)
		}
	}
	if s.StaleAfterBlocks < 2 || s.StaleAfterBlocks > maxBlocks || s.MaxReadAgeSeconds == 0 || s.MaxReadAgeSeconds > maxSeconds {
		return invalid("source %s needs stale_after_blocks of 2 to %d and max_read_age_seconds of 1 to %d", s.Id, maxBlocks, maxSeconds)
	}
	if s.StaleAfterSeconds != 0 && (s.StaleAfterSeconds < minStaleSeconds || s.StaleAfterSeconds > maxSeconds) {
		return invalid("source %s needs stale_after_seconds of %d to %d, or 0 for %d", s.Id, minStaleSeconds, maxSeconds, defaultStaleSeconds)
	}
	return nil
}

// ActiveAt reports whether precommits of a height count.
func (s Source) ActiveAt(height int64) bool {
	return s.ActivationHeight > 0 && height >= s.ActivationHeight
}

// Covers reports whether the source answers for a network.
func (s Source) Covers(network string) bool { return slices.Contains(s.Networks, network) }

// VerdictOf returns what a category means to x/policy.
func (s Source) VerdictOf(category string) policy.Verdict {
	for _, v := range s.Verdicts {
		if v.Category == category {
			return v.Verdict
		}
	}
	return policy.Verdict_VERDICT_REVIEW
}

// ComparePublications orders publications by the source version they were read
// under, and then by their number. A new version thus replaces everything from
// before it, also a publication whose number was wrong.
func ComparePublications(version, publication, otherVersion, otherPublication uint64) int {
	return cmp.Or(cmp.Compare(version, otherVersion), cmp.Compare(publication, otherPublication))
}

// CompareChanges orders changes by the membership they are for.
func CompareChanges(a, b Change) int {
	return cmp.Or(strings.Compare(a.Network, b.Network), bytes.Compare(a.Address, b.Address), strings.Compare(a.Record, b.Record))
}

// Validate checks one change.
func (c Change) Validate() error {
	if err := validateWallet(c.Network, c.Address); err != nil {
		return err
	}
	if err := pledgeway.ValidateID(c.Record, maxLabel); err != nil {
		return err
	}
	switch c.Operation {
	case Operation_OPERATION_ADD:
		return pledgeway.ValidateID(c.Category, maxLabel)
	case Operation_OPERATION_REMOVE:
		if c.Category != "" {
			return invalid("a removal has no category")
		}
		return nil
	}
	return invalid("operation %d is not known", c.Operation)
}

func validateWallet(network string, address []byte) error {
	if !networkPattern.MatchString(network) || len(address) == 0 || len(address) > maxAddress {
		return invalid("a wallet needs a CAIP-2 network ID and an address of 1 to %d bytes", maxAddress)
	}
	return nil
}

// Validate checks one report without looking at the state.
func (r SourceReport) Validate() error {
	if len(r.Source) == 0 || len(r.Source) > maxSourceID || r.Publication == 0 || len(r.Evidence) != sha256.Size {
		return invalid("a report needs a source, a publication and its digest")
	}
	if r.Complete && (len(r.Changes) > 0 || r.Batch != nil) || !r.Complete && r.ConfirmedIndex != 0 || len(r.Changes) > maxChanges || r.Batch != nil && len(r.Changes) > 0 {
		return invalid("a report confirms the stored list, or has at most %d changes or a batch", maxChanges)
	}
	if b := r.Batch; b != nil && (b.Changes == 0 || b.Changes > maxBatch || len(b.Hash) != sha256.Size) {
		return invalid("a batch needs a hash and 1 to %d changes", maxBatch)
	}
	for i, c := range r.Changes {
		if err := c.Validate(); err != nil {
			return err
		}
		if i > 0 && CompareChanges(r.Changes[i-1], c) >= 0 {
			return invalid("the changes are repeated or out of order")
		}
	}
	return nil
}

// DecodeSlot decodes one validator's reports.
func DecodeSlot(b []byte) ([]SourceReport, error) {
	var s WalletSlot
	if len(b) > MaxSlotBytes {
		return nil, errorsmod.Wrapf(pledgeway.ErrLimit, "a wallet slot of %d bytes is over %d", len(b), MaxSlotBytes)
	}
	if err := pledgeway.DecodeCanonical(b, &s); err != nil {
		return nil, err
	}
	if len(s.Reports) > MaxSources {
		return nil, errorsmod.Wrapf(pledgeway.ErrLimit, "a wallet slot has at most %d reports", MaxSources)
	}
	for i, r := range s.Reports {
		if err := r.Validate(); err != nil {
			return nil, err
		}
		if i > 0 && r.Source <= s.Reports[i-1].Source {
			return nil, invalid("the reports are repeated or out of order")
		}
	}
	return s.Reports, nil
}

// VoteFor returns what a validator agrees to with one change of a report.
func VoteFor(chainID string, height int64, r SourceReport, c Change) ChangeVote {
	return ChangeVote{
		Schema: changeVoteSchema, ChainId: chainID, Height: height, Source: r.Source, Version: r.Version,
		Publication: r.Publication, Evidence: r.Evidence, Change: c,
	}
}

// Digest is the SHA-256 of the vote's signing bytes.
func (v ChangeVote) Digest() ([]byte, error) {
	b, err := pledgeway.SigningBytes(pledgeway.WalletChangeDomain, &v)
	return pledgeway.Hash(b), err
}

// FreshAt reports whether the confirmation is recent. It is stale at the exact
// limit. blockTime is zero when the time of the height is not known.
func (c Checkpoint) FreshAt(s Source, height, blockTime int64) bool {
	return height >= c.SignedHeight && height-c.SignedHeight < int64(s.StaleAfterBlocks) &&
		(blockTime == 0 || blockTime-c.ConfirmedAt < s.StaleSeconds())
}

// StaleSeconds is how long a confirmation counts, in block time.
func (s Source) StaleSeconds() int64 {
	if s.StaleAfterSeconds == 0 {
		return defaultStaleSeconds
	}
	return int64(s.StaleAfterSeconds)
}
