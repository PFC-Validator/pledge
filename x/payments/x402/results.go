package x402

import (
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"

	"github.com/terra-money/core/v2/x/pledgeway"
)

// Result is what a paid request produced.
type Result struct {
	Payer        string      `json:"payer"`
	ResourceHash []byte      `json:"resourceHash"`
	Settlement   Settlement  `json:"settlement"`
	Status       int         `json:"status"`
	Header       http.Header `json:"header"`
	Body         []byte      `json:"body"`
}

// Results keeps results in a directory, one file for each charge. They are
// never deleted, because a payer may ask again at any time.
type Results struct{ Dir string }

func (r Results) path(chargeID string) string {
	return filepath.Join(r.Dir, pledgeway.HashHex([]byte(chargeID))+".json")
}

// Get returns the result of a charge, or nil.
func (r Results) Get(chargeID string) (*Result, error) {
	b, err := os.ReadFile(r.path(chargeID))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var result Result
	return &result, json.Unmarshal(b, &result)
}

// Put stores a result. It is on disk, complete, when Put returns.
func (r Results) Put(chargeID string, result Result) error {
	b, err := json.Marshal(result)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(r.Dir, "new-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(b)
	if err := errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), r.path(chargeID)); err != nil {
		return err
	}
	dir, err := os.Open(r.Dir)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}
