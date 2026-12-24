package types

import (
	"bytes"
	"math/rand"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	policy "github.com/terra-money/core/v2/x/policy/types"
)

func validSource() Source {
	return Source{
		Id: "ofac/sdn", Version: 1, Parser: "p/1", Networks: []string{"eip155:1"}, StaleAfterBlocks: 10, MaxReadAgeSeconds: 10,
		Verdicts: []CategoryVerdict{{Category: "SDN", Verdict: policy.Verdict_VERDICT_BLOCK}},
	}
}

func TestSourceValidate(t *testing.T) {
	require.NoError(t, validSource().Validate())
	for name, change := range map[string]func(*Source){
		"id without namespace": func(s *Source) { s.Id = "sdn" }, "long id": func(s *Source) { s.Id = "a/" + strings.Repeat("b", 63) },
		"version": func(s *Source) { s.Version = 0 }, "parser": func(s *Source) { s.Parser = "" }, "height": func(s *Source) { s.ActivationHeight = -1 },
		"no network": func(s *Source) { s.Networks = nil }, "bad network": func(s *Source) { s.Networks = []string{"ETH"} },
		"network twice":  func(s *Source) { s.Networks = []string{"eip155:1", "eip155:1"} },
		"allow verdict":  func(s *Source) { s.Verdicts[0].Verdict = policy.Verdict_VERDICT_UNSPECIFIED },
		"category twice": func(s *Source) { s.Verdicts = append(s.Verdicts, s.Verdicts[0]) },
		"stale at once":  func(s *Source) { s.StaleAfterBlocks = 1 }, "stale seconds": func(s *Source) { s.StaleAfterSeconds = minStaleSeconds - 1 }, "read age": func(s *Source) { s.MaxReadAgeSeconds = 0 },
	} {
		s := validSource()
		change(&s)
		require.Error(t, s.Validate(), name)
	}
}

func TestReportValidate(t *testing.T) {
	change := func(record string) Change {
		return Change{Network: "eip155:1", Address: []byte{1}, Record: record, Category: "c", Operation: Operation_OPERATION_ADD}
	}
	valid := func() SourceReport {
		return SourceReport{Source: "a/b", Version: 1, Publication: 1, Evidence: make([]byte, 32), Changes: []Change{change("1"), change("2")}}
	}
	require.NoError(t, valid().Validate())
	require.NoError(t, SourceReport{Source: "a/b", Publication: 1, Evidence: make([]byte, 32), Complete: true, ConfirmedIndex: 4}.Validate())
	require.NoError(t, SourceReport{Source: "a/b", Publication: 1, Evidence: make([]byte, 32)}.Validate(), "it says that the list is out of date")
	require.NoError(t, SourceReport{Source: "a/b", Publication: 1, Evidence: make([]byte, 32), Batch: &Batch{Changes: 1, Hash: make([]byte, 32)}}.Validate())
	for name, spoil := range map[string]func(*SourceReport){
		"no source": func(r *SourceReport) { r.Source = "" }, "no publication": func(r *SourceReport) { r.Publication = 0 },
		"short evidence": func(r *SourceReport) { r.Evidence = r.Evidence[1:] }, "complete with changes": func(r *SourceReport) { r.Complete = true },
		"complete with a batch": func(r *SourceReport) {
			*r = SourceReport{Source: "a/b", Publication: 1, Evidence: make([]byte, 32), Complete: true, Batch: &Batch{Changes: 1, Hash: make([]byte, 32)}}
		},
		"batch and changes":      func(r *SourceReport) { r.Batch = &Batch{Changes: 1, Hash: make([]byte, 32)} },
		"empty batch":            func(r *SourceReport) { r.Changes, r.Batch = nil, &Batch{Hash: make([]byte, 32)} },
		"batch without a hash":   func(r *SourceReport) { r.Changes, r.Batch = nil, &Batch{Changes: 1} },
		"batch over the limit":   func(r *SourceReport) { r.Changes, r.Batch = nil, &Batch{Changes: maxBatch + 1, Hash: make([]byte, 32)} },
		"index without complete": func(r *SourceReport) { r.ConfirmedIndex = 1 },
		"twice":                  func(r *SourceReport) { r.Changes[1] = r.Changes[0] }, "order": func(r *SourceReport) { r.Changes[0], r.Changes[1] = r.Changes[1], r.Changes[0] },
		"operation": func(r *SourceReport) { r.Changes[0].Operation = 9 }, "removal with a category": func(r *SourceReport) { r.Changes[0].Operation = Operation_OPERATION_REMOVE },
		"no category": func(r *SourceReport) { r.Changes[0].Category = "" }, "no address": func(r *SourceReport) { r.Changes[0].Address = nil },
		"long address": func(r *SourceReport) { r.Changes[0].Address = make([]byte, 65) }, "network": func(r *SourceReport) { r.Changes[0].Network = "x" },
		"too many": func(r *SourceReport) { r.Changes = make([]Change, maxChanges+1) },
		// Contradictory statements about one membership are a repeat.
		"add and remove": func(r *SourceReport) {
			r.Changes[1] = r.Changes[0]
			r.Changes[1].Operation, r.Changes[1].Category = Operation_OPERATION_REMOVE, ""
		},
	} {
		r := valid()
		spoil(&r)
		require.Error(t, r.Validate(), name)
	}
}

func TestSlotDecoding(t *testing.T) {
	r := SourceReport{Source: "a/b", Version: 1, Publication: 1, Evidence: make([]byte, 32), Complete: true}
	b, err := (&WalletSlot{Reports: []SourceReport{r}}).Marshal()
	require.NoError(t, err)
	_, err = DecodeSlot(b)
	require.NoError(t, err)
	_, err = DecodeSlot(append(bytes.Clone(b), 0x78, 1))
	require.Error(t, err)
	twice, err := (&WalletSlot{Reports: []SourceReport{r, r}}).Marshal()
	require.NoError(t, err)
	_, err = DecodeSlot(twice)
	require.Error(t, err)
	_, err = DecodeSlot(make([]byte, MaxSlotBytes+1))
	require.Error(t, err)

	random := rand.New(rand.NewSource(1))
	for range 20_000 {
		c := bytes.Clone(b)
		c[random.Intn(len(c))] = byte(random.Intn(256))
		if reports, err := DecodeSlot(c); err == nil {
			again, err := (&WalletSlot{Reports: reports}).Marshal()
			require.NoError(t, err)
			require.Equal(t, c, again)
		}
	}
}
