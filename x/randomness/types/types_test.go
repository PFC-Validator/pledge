package types_test

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"slices"
	"testing"

	circl "github.com/cloudflare/circl/sign/bls"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/gogoproto/jsonpb"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/randomness/beacon"
	"github.com/terra-money/core/v2/x/randomness/randomnesstest"
	"github.com/terra-money/core/v2/x/randomness/types"
)

const chainID = "Pledgeway-test"

func validators(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = sdk.ConsAddress(fmt.Appendf(nil, "validator%011d", i)).String()
	}
	return out
}

func committee(t testing.TB, n, threshold int) (types.Epoch, []*beacon.Keys) {
	e, files := randomnesstest.Committee("types", chainID, types.Epoch{Number: 1, ActivationHeight: 10, RoundInterval: 5}, threshold, validators(n)...)
	keys := make([]*beacon.Keys, n)
	for i, f := range files {
		k, err := beacon.NewKeys(chainID, f)
		require.NoError(t, err)
		keys[i] = k
	}
	return e, keys
}

func population(n int) types.Population {
	p := types.Population{Subject: "funder", Period: "2026-12", EligibilityHeight: 11, Count: uint32(n), SampleSize: 5}
	for i := range n {
		p.Members = append(p.Members, fmt.Sprintf("demo/R%03d", i+1))
	}
	return p
}

// proof draws five of a hundred with the shares of the given holders.
func proof(t testing.TB, e types.Epoch, keys []*beacon.Keys, holders ...int) types.DrawProof {
	pop := population(100)
	p := types.DrawProof{Key: e.Key, Population: &pop, Request: types.DrawRequest{
		ChainId: chainID, Draw: "demo/audit.2026-12.funder", InputCommitment: pop.Commitment(), SamplingRule: 1,
		Epoch: 1, KeyId: e.KeyId, Round: 1, CutoffHeight: 15,
	}}
	message := types.Round{Epoch: 1, Number: 1, KeyId: e.KeyId}.Message(chainID)
	var shares []beacon.Share
	for _, i := range holders {
		s, err := keys[i].Sign(1, message)
		require.NoError(t, err)
		shares = append(shares, beacon.Share{Index: uint32(i), Signature: s})
	}
	var err error
	p.Signature, err = beacon.Recover(shares, int(e.Key.Threshold))
	require.NoError(t, err)
	p, err = p.Verify(e.Key.Public())
	require.NoError(t, err)
	return p
}

// vectors is testdata/vectors.json, the steps of checking testdata/proof.json,
// for implementations in other languages.
type vectors struct {
	GroupPublicKey    string   `json:"group_public_key"`
	KeyID             string   `json:"key_id"`
	RoundMessage      string   `json:"round_message"`
	Signature         string   `json:"signature"`
	Output            string   `json:"output"`
	RequestCommitment string   `json:"request_commitment"`
	InputCommitment   string   `json:"input_commitment"`
	Seed              string   `json:"seed"`
	Sample            []string `json:"sample"`
}

func TestVectors(t *testing.T) {
	e, keys := committee(t, 4, 3)
	p := proof(t, e, keys, 0, 1, 2)
	message := types.Round{Epoch: 1, Number: 1, KeyId: e.KeyId}.Message(chainID)
	got := vectors{
		GroupPublicKey: hex.EncodeToString(e.Key.Public()), KeyID: hex.EncodeToString(e.KeyId), RoundMessage: hex.EncodeToString(message),
		Signature: hex.EncodeToString(p.Signature), Output: hex.EncodeToString(p.Output),
		RequestCommitment: hex.EncodeToString(p.Request.Commitment()), InputCommitment: hex.EncodeToString(p.Request.InputCommitment),
		Seed: hex.EncodeToString(p.Seed), Sample: p.Sample,
	}
	const path = "testdata/vectors.json"
	if os.Getenv("UPDATE_VECTORS") != "" {
		b, err := json.MarshalIndent(got, "", "  ")
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, append(b, '\n'), 0o644))
		text, err := (&jsonpb.Marshaler{OrigName: true, Indent: "  "}).MarshalToString(&types.QueryProofResponse{Proof: p})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile("testdata/proof.json", []byte(text+"\n"), 0o644))
	}
	stored, err := os.ReadFile("testdata/proof.json")
	require.NoError(t, err)
	var response types.QueryProofResponse
	require.NoError(t, jsonpb.UnmarshalString(string(stored), &response))
	require.Equal(t, p, response.Proof)
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	var want vectors
	require.NoError(t, json.Unmarshal(b, &want))
	require.Equal(t, want, got)

	// Another BLS library accepts the group signature as an ordinary one.
	key := new(circl.PublicKey[circl.KeyG2SigG1])
	require.NoError(t, key.UnmarshalBinary(e.Key.Public()))
	require.True(t, circl.Verify(key, message, p.Signature))
	require.False(t, circl.Verify(key, append(message, 0), p.Signature))
}

func TestEverySubsetGivesTheSameBytes(t *testing.T) {
	e, keys := committee(t, 7, 5)
	want := proof(t, e, keys, 0, 1, 2, 3, 4)
	r := rand.New(rand.NewSource(1))
	for range 25 {
		require.Equal(t, want, proof(t, e, keys, r.Perm(7)[:5]...))
	}
	require.Len(t, want.Sample, 5)
	slices.Sort(want.Sample)
	require.Len(t, slices.Compact(want.Sample), 5)
	_, err := beacon.Recover([]beacon.Share{{Index: 0, Signature: want.Signature}}, 5)
	require.Error(t, err)
}

func TestProofRefusesEveryChange(t *testing.T) {
	e, keys := committee(t, 4, 3)
	good := proof(t, e, keys, 1, 2, 3)
	other, _ := randomnesstest.Committee("other", chainID, types.Epoch{Number: 1, ActivationHeight: 10, RoundInterval: 5}, 3, validators(4)...)
	for name, change := range map[string]func(p *types.DrawProof){
		"chain":             func(p *types.DrawProof) { p.Request.ChainId = "Pledgeway-2" },
		"epoch":             func(p *types.DrawProof) { p.Request.Epoch = 2 },
		"round":             func(p *types.DrawProof) { p.Request.Round = 2 },
		"draw":              func(p *types.DrawProof) { p.Request.Draw = "demo/other" },
		"cutoff":            func(p *types.DrawProof) { p.Request.CutoffHeight++ },
		"key ID":            func(p *types.DrawProof) { p.Request.KeyId = other.KeyId },
		"rule":              func(p *types.DrawProof) { p.Request.SamplingRule = 2 },
		"no rule":           func(p *types.DrawProof) { p.Request.SamplingRule = 0 },
		"key":               func(p *types.DrawProof) { p.Key, p.Request.KeyId = other.Key, other.KeyId },
		"simulated":         func(p *types.DrawProof) { p.Key.Simulated = false },
		"commitment":        func(p *types.DrawProof) { p.Key.Commitments[1] = other.Key.Commitments[1] },
		"signature":         func(p *types.DrawProof) { p.Signature[40] ^= 1 },
		"no signature":      func(p *types.DrawProof) { p.Signature = nil },
		"identity":          func(p *types.DrawProof) { p.Signature = append([]byte{0xc0}, make([]byte, 47)...) },
		"output":            func(p *types.DrawProof) { p.Output[0] ^= 1 },
		"seed":              func(p *types.DrawProof) { p.Seed[0] ^= 1 },
		"member":            func(p *types.DrawProof) { p.Population.Members[99] = "demo/R999" },
		"missing member":    func(p *types.DrawProof) { p.Population.Members, p.Population.Count = p.Population.Members[1:], 99 },
		"count":             func(p *types.DrawProof) { p.Population.Count = 99 },
		"sample size":       func(p *types.DrawProof) { p.Population.SampleSize = 6 },
		"eligibility":       func(p *types.DrawProof) { p.Population.EligibilityHeight++ },
		"sample":            func(p *types.DrawProof) { p.Sample[0] = p.Sample[1] },
		"sample order":      func(p *types.DrawProof) { p.Sample[0], p.Sample[1] = p.Sample[1], p.Sample[0] },
		"sample, no others": func(p *types.DrawProof) { p.Population = nil },
	} {
		b, err := good.Marshal()
		require.NoError(t, err)
		var p types.DrawProof
		require.NoError(t, p.Unmarshal(b))
		_, err = p.Verify(e.Key.Public())
		require.NoError(t, err)
		change(&p)
		_, err = p.Verify(e.Key.Public())
		require.Error(t, err, name)
	}
	_, err := good.Verify(other.Key.Public())
	require.Error(t, err, "the reader's own key decides")
}

// Every member must be as likely as any other, at every place in the sample.
func TestSampleIsUniform(t *testing.T) {
	const n, size, runs = 7, 3, 21_000
	var at [size][n]int
	seed := make([]byte, 32)
	r := rand.New(rand.NewSource(2))
	for range runs {
		r.Read(seed)
		s, err := beacon.Sample(seed, n, size)
		require.NoError(t, err)
		require.True(t, s[0] != s[1] && s[0] != s[2] && s[1] != s[2])
		for i, v := range s {
			at[i][v]++
		}
	}
	for i := range at {
		for _, count := range at[i] {
			require.InDelta(t, runs/n, count, 300)
		}
	}
	all, err := beacon.Sample(seed, 50, 50)
	require.NoError(t, err)
	slices.Sort(all)
	for i, v := range all {
		require.EqualValues(t, i, v)
	}
	_, err = beacon.Sample(seed, 4, 5)
	require.Error(t, err)
	_, err = beacon.Sample(seed[1:], 4, 1)
	require.Error(t, err)
}

func TestEpochRefusals(t *testing.T) {
	good, _ := committee(t, 4, 3)
	again, err := good.Assign(chainID)
	require.NoError(t, err)
	require.Equal(t, good, again)
	_, err = good.Assign("Pledgeway-2")
	require.Error(t, err, "confirmations are for one chain")
	wide, _ := committee(t, 4, 3)
	for name, change := range map[string]func(e *types.Epoch){
		"number":         func(e *types.Epoch) { e.Number = 2 },
		"no activation":  func(e *types.Epoch) { e.ActivationHeight = 0 },
		"no interval":    func(e *types.Epoch) { e.RoundInterval = 0 },
		"ciphersuite":    func(e *types.Epoch) { e.Key.Ciphersuite = "x" },
		"threshold":      func(e *types.Epoch) { e.Key.Threshold = 2 },
		"too few":        func(e *types.Epoch) { e.Participants = e.Participants[:2] },
		"order":          func(e *types.Epoch) { e.Participants[0], e.Participants[1] = e.Participants[1], e.Participants[0] },
		"index":          func(e *types.Epoch) { e.Participants[3].Index = 5 },
		"index too high": func(e *types.Epoch) { e.Participants[3].Index = 64 },
		"validator":      func(e *types.Epoch) { e.Participants[3].Validator = validators(5)[4] },
		"twice":          func(e *types.Epoch) { e.Participants[3].Validator = e.Participants[2].Validator },
		"address":        func(e *types.Epoch) { e.Participants[3].Validator = "x" },
		"confirmation":   func(e *types.Epoch) { e.Participants[3].Confirmation = e.Participants[2].Confirmation },
		"commitment":     func(e *types.Epoch) { e.Key.Commitments[2] = e.Key.Commitments[1] },
		"not a point":    func(e *types.Epoch) { e.Key.Commitments[0] = make([]byte, 96) },
		"identity":       func(e *types.Epoch) { e.Key.Commitments[0] = append([]byte{0xc0}, make([]byte, 95)...) },
	} {
		e := wide
		e.Participants, e.Key.Commitments = slices.Clone(wide.Participants), slices.Clone(wide.Key.Commitments)
		change(&e)
		_, err := e.Assign(chainID)
		require.Error(t, err, name)
	}
	half, _ := committee(t, 4, 3)
	half.Key.Threshold, half.Key.Commitments = 2, half.Key.Commitments[:2]
	_, err = half.Assign(chainID)
	require.ErrorContains(t, err, "more than half")
}

func TestRoundSchedule(t *testing.T) {
	e := types.Epoch{Number: 1, ActivationHeight: 10, RoundInterval: 5}
	for height, round := range map[int64]uint64{10: 1, 14: 1, 15: 2, 19: 2, 20: 3} {
		require.Equal(t, round, e.NextRound(height))
		cutoff, ok := e.Cutoff(round)
		require.True(t, ok)
		require.Greater(t, cutoff, height)
	}
	_, ok := e.Cutoff(0)
	require.False(t, ok)
	_, ok = e.Cutoff(^uint64(0))
	require.False(t, ok)
}

// No bytes from a validator may panic, and none may pass as a share.
func FuzzShare(f *testing.F) {
	e, keys := committee(f, 4, 3)
	message := types.Round{Epoch: 1, Number: 1, KeyId: e.KeyId}.Message(chainID)
	s, err := keys[0].Sign(1, message)
	require.NoError(f, err)
	slot := types.BeaconSlot{Shares: []types.Share{{Epoch: 1, Round: 1, Signature: s}}}
	b, err := slot.Marshal()
	require.NoError(f, err)
	f.Add(b)
	for i := range b {
		changed := slices.Clone(b)
		changed[i] ^= 0x80
		f.Add(changed)
	}
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		shares, err := types.DecodeSlot(data)
		if err != nil {
			return
		}
		for _, x := range shares {
			if beacon.Verify(e.Participants[0].PublicShare, message, x.Signature) == nil {
				require.Equal(t, s, x.Signature)
			}
		}
	})
}

func BenchmarkCheckShare(b *testing.B) {
	e, keys := committee(b, 4, 3)
	message := types.Round{Epoch: 1, Number: 1, KeyId: e.KeyId}.Message(chainID)
	s, err := keys[0].Sign(1, message)
	require.NoError(b, err)
	for b.Loop() {
		require.NoError(b, beacon.Verify(e.Participants[0].PublicShare, message, s))
	}
}

func BenchmarkRecover43Of64(b *testing.B) {
	e, keys := committee(b, 64, 43)
	message := types.Round{Epoch: 1, Number: 1, KeyId: e.KeyId}.Message(chainID)
	var shares []beacon.Share
	for i := range 43 {
		s, err := keys[i].Sign(1, message)
		require.NoError(b, err)
		shares = append(shares, beacon.Share{Index: uint32(i), Signature: s})
	}
	for b.Loop() {
		_, err := beacon.Recover(shares, 43)
		require.NoError(b, err)
	}
}
