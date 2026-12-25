package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const testdata = "../../x/randomness/types/testdata/"

func TestVerify(t *testing.T) {
	b, err := os.ReadFile(testdata + "vectors.json")
	require.NoError(t, err)
	var v struct {
		Key        string   `json:"group_public_key"`
		Commitment string   `json:"input_commitment"`
		Sample     []string `json:"sample"`
	}
	require.NoError(t, json.Unmarshal(b, &v))
	b, err = os.ReadFile(testdata + "proof.json")
	require.NoError(t, err)
	var response struct {
		Proof map[string]any `json:"proof"`
	}
	require.NoError(t, json.Unmarshal(b, &response))
	write := func(name string, m any) string {
		b, err := json.Marshal(m)
		require.NoError(t, err)
		path := filepath.Join(t.TempDir(), name)
		require.NoError(t, os.WriteFile(path, b, 0o600))
		return path
	}
	verify := func(args ...string) (string, error) {
		var out bytes.Buffer
		err := run(args, &out)
		return out.String(), err
	}

	whole, err := verify("-key", v.Key, testdata+"proof.json")
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(whole, "VERIFIED\n"))
	require.Contains(t, whole, "SIMULATED KEY")
	for _, id := range v.Sample {
		require.Contains(t, whole, id)
	}
	inner, err := verify("-key", v.Key, write("proof.json", response.Proof))
	require.NoError(t, err)
	require.Equal(t, whole, inner)

	// Without the population in the proof, a file gives the same sample.
	population := write("population.json", response.Proof["population"])
	commitment, err := verify("commit", population)
	require.NoError(t, err)
	require.Equal(t, v.Commitment+"\n", commitment)
	delete(response.Proof, "population")
	delete(response.Proof, "sample")
	bare := write("bare.json", response.Proof)
	out, err := verify("-key", v.Key, bare)
	require.NoError(t, err)
	require.Contains(t, out, "The sample was not checked")
	out, err = verify("-key", v.Key, "-population", population, bare)
	require.NoError(t, err)
	require.Equal(t, whole, out)

	for name, args := range map[string][]string{
		"no key":      {testdata + "proof.json"},
		"another key": {"-key", strings.Replace(v.Key, "9", "8", 1), testdata + "proof.json"},
		"not a proof": {"-key", v.Key, testdata + "vectors.json"},
		"no file":     {"-key", v.Key, "missing.json"},
	} {
		out, err := verify(args...)
		require.Error(t, err, name)
		require.Empty(t, out, name)
	}
	response.Proof["output"] = strings.Repeat("A", 43) + "="
	_, err = verify("-key", v.Key, write("changed.json", response.Proof))
	require.Error(t, err)
}
