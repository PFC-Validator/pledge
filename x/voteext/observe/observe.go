// Package observe reads prices and wallet lists outside consensus. A sidecar
// runs readers against the publishers. The node polls the sidecar in the
// background and caches the last good answer, and its vote extensions read
// only that cache.
package observe

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Limits on what one answer may hold.
const (
	MaxQuotes  = 64
	MaxLists   = 16
	MaxRecords = 20_000

	maxText    = 128
	maxAddress = 64
)

// Reader reads one publisher, or the sidecar. An error means that the reader
// has nothing to say. It must never return part of a list.
type Reader interface {
	// Name is unique among the readers of one collector.
	Name() string
	Read(ctx context.Context) (Observations, error)
}

// Observations is what readers have found.
type Observations struct {
	Quotes []Quote `json:"quotes"`
	Lists  []List  `json:"lists"`
}

// Quote is a provider's price, still in the provider's own notation.
type Quote struct {
	Source string `json:"source"`
	// Base and Quote are exact asset names.
	Base  string `json:"base"`
	Quote string `json:"quote"`
	// Price is a decimal number.
	Price string `json:"price"`
	// ObservedAt is the provider's own time in Unix seconds.
	ObservedAt int64 `json:"observed_at"`
	// Simulated marks fixture data.
	Simulated bool `json:"simulated"`
}

// List is one complete publication of a wallet list.
type List struct {
	Source string `json:"source"`
	// Parser names the format and its version.
	Parser string `json:"parser"`
	// Publication orders the publications. It comes from the file.
	Publication uint64 `json:"publication"`
	// Digest is the SHA-256 of the file.
	Digest []byte `json:"digest"`
	// Records are sorted and free of repeats.
	Records []Record `json:"records"`
	// Skipped counts the wallets whose type has no network mapping.
	Skipped map[string]int `json:"skipped,omitempty"`
	// ReadAt is when the publisher was last read, in Unix seconds. The
	// publication itself may be older.
	ReadAt    int64 `json:"read_at"`
	Simulated bool  `json:"simulated"`
}

// Record is one wallet of a list.
type Record struct {
	Network  string `json:"network"`
	Address  []byte `json:"address"`
	ID       string `json:"id"`
	Category string `json:"category"`
}

func compareRecords(a, b Record) int {
	return cmp.Or(strings.Compare(a.Network, b.Network), bytes.Compare(a.Address, b.Address), strings.Compare(a.ID, b.ID))
}

// canonical sorts the records and drops exact repeats, so that the order in
// the file does not matter.
func (l *List) canonical() error {
	slices.SortFunc(l.Records, compareRecords)
	l.Records = slices.CompactFunc(l.Records, func(a, b Record) bool {
		return compareRecords(a, b) == 0 && a.Category == b.Category
	})
	return l.validate()
}

func (l List) validate() error {
	if l.Publication == 0 || len(l.Digest) != 32 || len(l.Records) > MaxRecords || !text(l.Source, l.Parser) {
		return fmt.Errorf("list %.80q has no publication or digest, or is over a limit", l.Source)
	}
	for i, r := range l.Records {
		if !text(r.Network, r.ID, r.Category) || len(r.Address) == 0 || len(r.Address) > maxAddress {
			return fmt.Errorf("record %d of list %s is incomplete or over a limit", i, l.Source)
		}
		if i > 0 && compareRecords(l.Records[i-1], r) >= 0 {
			return fmt.Errorf("record %s of list %s is out of order or contradicts itself", r.ID, l.Source)
		}
	}
	return nil
}

// Validate checks an answer from another process.
func (o Observations) Validate() error {
	if len(o.Quotes) > MaxQuotes || len(o.Lists) > MaxLists {
		return errors.New("too many quotes or lists")
	}
	for i, q := range o.Quotes {
		if !text(q.Source, q.Base, q.Quote, q.Price) || slices.ContainsFunc(o.Quotes[:i], q.same) {
			return fmt.Errorf("quote %.80q/%.80q is incomplete or repeated", q.Base, q.Quote)
		}
	}
	for i, l := range o.Lists {
		if err := l.validate(); err != nil {
			return err
		}
		if slices.ContainsFunc(o.Lists[:i], func(other List) bool { return other.Source == l.Source }) {
			return fmt.Errorf("list %s is repeated", l.Source)
		}
	}
	return nil
}

func (q Quote) same(other Quote) bool {
	return q.Source == other.Source && q.Base == other.Base && q.Quote == other.Quote
}

func text(fields ...string) bool {
	return !slices.ContainsFunc(fields, func(s string) bool { return s == "" || len(s) > maxText })
}
