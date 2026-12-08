// pledge-hybrid enrolls a local FilePV key pair and assembles public
// registrations into the checkpoint used by Pledge v3 consensus.
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"

	"github.com/cometbft/cometbft/crypto/ed25519"
	"github.com/cometbft/cometbft/crypto/mldsa65"
	cmtjson "github.com/cometbft/cometbft/libs/json"
	"github.com/cometbft/cometbft/privval"
	"github.com/cometbft/cometbft/types"
)

type registration struct {
	ChainID string                      `json:"chain_id"`
	Height  int64                       `json:"height"`
	Pair    types.CompanionRegistration `json:"pair"`
}
type references struct {
	Ed string `json:"ed25519_key_file"`
	PQ string `json:"ml_dsa_65_key_file"`
}

// Publish complete bytes atomically. An existing identical file is reusable.
func create(path string, b []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".pledge-hybrid-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = os.Link(f.Name(), path); errors.Is(err, os.ErrExist) {
		saved, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		if bytes.Equal(saved, b) {
			return nil
		}
		return fmt.Errorf("%s already exists with different contents: %w", path, os.ErrExist)
	}
	return err
}

func resolve(dir, path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(dir, path)
}

func decode(data []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return errors.New("unexpected trailing JSON")
	}
	return nil
}

func enroll(dir, chain string, h int64, output string) error {
	desc := filepath.Join(dir, privval.SignerKeyRefsFilename)
	refs := references{Ed: "priv_validator_key.json", PQ: "priv_validator_mldsa65.json"}
	stored, err := os.ReadFile(desc)
	fresh := errors.Is(err, os.ErrNotExist)
	if !fresh {
		if err != nil {
			return err
		}
		if err := decode(stored, &refs); err != nil {
			return fmt.Errorf("invalid signer descriptor")
		}
		var exact map[string]json.RawMessage
		if err := json.Unmarshal(stored, &exact); err != nil || len(exact) != 2 || exact["ed25519_key_file"] == nil || exact["ml_dsa_65_key_file"] == nil || refs.Ed == "" || refs.PQ == "" {
			return errors.New("both signer key references are required")
		}
	}
	primary, err := os.ReadFile(resolve(dir, refs.Ed))
	if err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(primary, &fields); err != nil || fields["companion_key"] != nil {
		return errors.New("expected standalone Ed25519 FilePV key file")
	}
	var fileKey privval.FilePVKey
	if err := cmtjson.Unmarshal(primary, &fileKey); err != nil {
		return errors.New("invalid FilePV primary key file")
	}
	ed, ok := fileKey.PrivKey.(ed25519.PrivKey)
	if !ok || len(ed) != ed25519.PrivateKeySize {
		return errors.New("expected an Ed25519 primary key")
	}
	pub := ed.PubKey().(ed25519.PubKey)
	if fileKey.PubKey == nil || !fileKey.PubKey.Equals(pub) || !bytes.Equal(fileKey.Address, pub.Address()) {
		return errors.New("inconsistent FilePV primary public key or address")
	}
	pqPath := resolve(dir, refs.PQ)
	packed, err := os.ReadFile(pqPath)
	if fresh && errors.Is(err, os.ErrNotExist) {
		candidate, err := mldsa65.GenPrivKey()
		if err != nil {
			return err
		}
		data, err := json.Marshal(candidate)
		if err != nil {
			return err
		}
		if err := create(pqPath, data); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		packed, err = os.ReadFile(pqPath)
		if err != nil {
			return err
		}
	} else if err != nil {
		return fmt.Errorf("read companion key: %w", err)
	}
	var pq mldsa65.PrivKey
	if err := json.Unmarshal(packed, &pq); err != nil {
		return errors.New("invalid ML-DSA-65 companion key")
	}
	if fresh {
		data, err := json.Marshal(refs)
		if err != nil {
			return err
		}
		if err := create(desc, data); err != nil {
			return err
		}
	}
	pair := types.CompanionRegistration{Primary: pub, Companion: pq.PubKey().(mldsa65.PubKey)}
	msg := pair.SignBytes(chain, h)
	if pair.Authorization, err = ed.Sign(msg); err != nil {
		return err
	}
	if pair.Possession, err = pq.Sign(msg); err != nil {
		return err
	}
	data, err := json.Marshal(registration{chain, h, pair})
	if err != nil {
		return err
	}
	return create(output, data)
}

func assemble(chain string, h int64, output string, inputs []string) error {
	if len(inputs) == 0 {
		return errors.New("provide at least one public registration")
	}
	doc := types.HybridCheckpoint{ChainID: chain, Height: h}
	for _, input := range inputs {
		data, err := os.ReadFile(input)
		if err != nil {
			return err
		}
		var item registration
		if err := decode(data, &item); err != nil {
			return err
		}
		if item.ChainID != chain || item.Height != h {
			return fmt.Errorf("chain or activation height mismatch in %s", input)
		}
		doc.Registrations = append(doc.Registrations, item.Pair)
	}
	sort.Slice(doc.Registrations, func(i, j int) bool {
		return bytes.Compare(doc.Registrations[i].Primary, doc.Registrations[j].Primary) < 0
	})
	data, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(data))
	dir, err := os.MkdirTemp(filepath.Dir(output), ".validate-checkpoint-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	tmp := filepath.Join(dir, "checkpoint.json")
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return err
	}
	if err := types.LoadHybridCheckpoint(chain, tmp, digest); err != nil {
		return err
	}
	if err := create(output, data); err != nil {
		return err
	}
	fmt.Printf("%s  %s\n", digest, output)
	return nil
}

func run(args []string) error {
	if len(args) == 0 || args[0] != "enroll" && args[0] != "assemble" {
		return errors.New("usage: pledge-hybrid {enroll|assemble} -chain-id ID -height H -out FILE [options]")
	}
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	chain := fs.String("chain-id", "", "target network chain ID")
	height := fs.Int64("height", 0, "first height requiring paired signatures")
	out := fs.String("out", "", "new public output file")
	var dir *string
	if args[0] == "enroll" {
		dir = fs.String("config", "", "stopped signer's configuration directory")
	}
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if *chain == "" || len(*chain) > types.MaxChainIDLen || *height < 1 || *out == "" {
		return errors.New("valid -chain-id, -height and -out are required")
	}
	if args[0] == "enroll" {
		if *dir == "" || fs.NArg() != 0 {
			return errors.New("enroll requires -config DIR")
		}
		return enroll(*dir, *chain, *height, *out)
	}
	return assemble(*chain, *height, *out, fs.Args())
}
func main() {
	if err := run(os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
