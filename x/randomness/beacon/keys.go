package beacon

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// KeyFile is one holder's secret share on disk. The ceremony writes it.
type KeyFile struct {
	ChainID string `json:"chain_id"`
	Epoch   uint64 `json:"epoch"`
	KeyID   string `json:"key_id"`
	Index   uint32 `json:"index"`
	Secret  string `json:"secret_share"`
}

// Save writes a new file that only its owner can read. It never replaces one.
func (k KeyFile) Save(path string) error {
	b, err := json.MarshalIndent(k, "", "  ")
	if err != nil {
		return err
	}
	return WriteSecret(path, append(b, '\n'))
}

// WriteSecret creates a file that only its owner can read.
func WriteSecret(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	if closed := f.Close(); err == nil {
		err = closed
	}
	return err
}

// ReadSecret reads a file and refuses one that others can read.
func ReadSecret(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s holds a secret and must be readable by its owner only", path)
	}
	return os.ReadFile(path)
}

type held struct {
	keyID  []byte
	index  uint32
	secret []byte
}

// Keys are the secret shares of one validator, one for each epoch in which it
// takes part.
type Keys struct{ epochs map[uint64]held }

// LoadKeys reads every .json file in a directory. A share for another chain
// is an error, because it means that the wrong directory is configured.
func LoadKeys(dir, chainID string) (*Keys, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return nil, err
	}
	if len(paths) == 0 {
		return nil, fmt.Errorf("there are no key files in %s", dir)
	}
	files := make([]KeyFile, len(paths))
	for i, path := range paths {
		b, err := ReadSecret(path)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(b, &files[i]); err != nil {
			// The text of a JSON error can quote the file.
			return nil, fmt.Errorf("%s is not a key file", path)
		}
	}
	return NewKeys(chainID, files...)
}

// NewKeys checks key files and keeps them in memory.
func NewKeys(chainID string, files ...KeyFile) (*Keys, error) {
	k := &Keys{epochs: map[uint64]held{}}
	for _, f := range files {
		if f.ChainID != chainID {
			return nil, fmt.Errorf("the share for epoch %d is for chain %q", f.Epoch, f.ChainID)
		}
		if _, ok := k.epochs[f.Epoch]; ok {
			return nil, fmt.Errorf("there are two shares for epoch %d", f.Epoch)
		}
		id, err := hex.DecodeString(f.KeyID)
		if err != nil {
			return nil, fmt.Errorf("the key ID for epoch %d is not hex", f.Epoch)
		}
		secret, err := hex.DecodeString(f.Secret)
		if err != nil || len(secret) != SecretSize {
			return nil, fmt.Errorf("the secret share for epoch %d is not valid", f.Epoch)
		}
		k.epochs[f.Epoch] = held{keyID: id, index: f.Index, secret: secret}
	}
	return k, nil
}

// Index returns the holder's index in an epoch's key.
func (k *Keys) Index(epoch uint64, keyID []byte) (uint32, bool) {
	h, ok := k.epochs[epoch]
	return h.index, ok && bytes.Equal(h.keyID, keyID)
}

// Sign signs with the share for an epoch.
func (k *Keys) Sign(epoch uint64, message []byte) ([]byte, error) {
	h, ok := k.epochs[epoch]
	if !ok {
		return nil, fmt.Errorf("there is no share for epoch %d", epoch)
	}
	return Sign(h.secret, message)
}
