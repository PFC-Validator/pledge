package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/cometbft/cometbft/crypto/ed25519"
	"github.com/cometbft/cometbft/privval"
	"github.com/cometbft/cometbft/types"
)

func TestEnrollmentAndAssembly(t *testing.T) {
	tmp := t.TempDir()
	var pubs []string
	for i := 0; i < 2; i++ {
		dir := filepath.Join(tmp, fmt.Sprint(i))
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		pv := privval.NewFilePV(ed25519.GenPrivKey(), filepath.Join(dir, "priv_validator_key.json"), filepath.Join(dir, "state.json"))
		pv.Save()
		path := filepath.Join(dir, "public.json")
		if err := enroll(dir, t.Name(), 4, path); err != nil {
			t.Fatal(err)
		}
		if err := enroll(dir, t.Name(), 4, path); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(dir, "priv_validator_mldsa65.json")); err != nil {
			t.Fatal(err)
		}
		if err := enroll(dir, t.Name(), 4, path); err == nil {
			t.Fatal("regenerated a missing enrolled secret")
		}
		pubs = append(pubs, path)
	}
	out := filepath.Join(tmp, "checkpoint")
	if err := assemble(t.Name(), 4, out, []string{pubs[0], pubs[0]}); err == nil {
		t.Fatal("accepted duplicate enrollment")
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatal("published invalid checkpoint")
	}
	if err := assemble(t.Name(), 5, out, pubs); err == nil {
		t.Fatal("accepted wrong height")
	}
	if err := assemble(t.Name(), 4, out, pubs); err != nil {
		t.Fatal(err)
	}
	if err := assemble(t.Name(), 4, out, []string{pubs[1], pubs[0]}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	var doc types.HybridCheckpoint
	if err := json.Unmarshal(raw, &doc); err != nil || len(doc.Registrations) != 2 {
		t.Fatalf("invalid document: %v", err)
	}
	if !types.HybridCheckpointMatches(t.Name(), 4, fmt.Sprintf("%x", sha256.Sum256(raw))) {
		t.Fatal("governance pin mismatch")
	}
	if types.HybridCheckpointMatches(t.Name(), 3, fmt.Sprintf("%x", sha256.Sum256(raw))) {
		t.Fatal("accepted wrong transition height")
	}
}
