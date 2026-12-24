package main

import (
	"crypto/cipher"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/terra-money/core/v2/x/pledgeway"
)

const saltSize = 32

var (
	errNotStored = errors.New("no such payload")
	errExpired   = errors.New("the payload is past its retention")
)

// record is one file. Data is the salt followed by the payload, sealed when
// the store has a key. It is gone once the record has expired, but the record
// stays, so that a reader learns of the gap.
type record struct {
	StoredAt int64  `json:"stored_at"`
	Expired  bool   `json:"expired,omitempty"`
	Sealed   bool   `json:"sealed,omitempty"`
	Data     []byte `json:"data,omitempty"`
}

// store keeps payloads by topic and commitment. aead is nil for a plain store
// and retain is zero to keep payloads for ever.
type store struct {
	dir    string
	aead   cipher.AEAD
	retain time.Duration
	now    func() time.Time
	mu     sync.Mutex
}

// path hashes the topic, so that no request chooses a file name.
func (s *store) path(topic, commitment string) string {
	return filepath.Join(s.dir, pledgeway.HashHex([]byte(topic)), commitment+".json")
}

func (r record) expiry(retain time.Duration) time.Time { return time.Unix(r.StoredAt, 0).Add(retain) }

func (s *store) over(r record) bool {
	return r.Expired || s.retain > 0 && !s.now().Before(r.expiry(s.retain))
}

// bound ties the sealed data to its place, so that swapped files do not open.
func bound(path string) []byte {
	return []byte(filepath.Base(filepath.Dir(path)) + "/" + filepath.Base(path))
}

// put stores data once and returns its commitment. Storing it again changes
// nothing, and does not bring an expired payload back.
func (s *store) put(topic string, salt, payload []byte) (string, error) {
	data := append(append([]byte(nil), salt...), payload...)
	commitment := pledgeway.HashHex(data)
	path := s.path(topic, commitment)
	s.mu.Lock()
	defer s.mu.Unlock()
	switch old, err := read(path); {
	case err == nil && s.over(old):
		return commitment, errExpired
	case err == nil:
		return commitment, nil
	case !errors.Is(err, errNotStored):
		return "", err
	}
	r := record{StoredAt: s.now().Unix(), Data: data}
	if s.aead != nil {
		nonce := make([]byte, s.aead.NonceSize())
		if _, err := rand.Read(nonce); err != nil {
			return "", err
		}
		r.Data, r.Sealed = s.aead.Seal(nonce, nonce, data, bound(path)), true
	}
	return commitment, write(path, r)
}

// get returns the salt and payload. With errExpired the record still says
// when the payload was stored.
func (s *store) get(topic, commitment string) (salt, payload []byte, r record, err error) {
	path := s.path(topic, commitment)
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, err = read(path); err != nil {
		return nil, nil, r, err
	}
	if s.over(r) {
		return nil, nil, r, errExpired
	}
	data := r.Data
	if r.Sealed {
		if s.aead == nil || len(data) < s.aead.NonceSize() {
			return nil, nil, r, errors.New("the record is sealed with a key this store does not have")
		}
		n := s.aead.NonceSize()
		if data, err = s.aead.Open(nil, data[:n], data[n:], bound(path)); err != nil {
			return nil, nil, r, err
		}
	}
	if len(data) < saltSize || pledgeway.HashHex(data) != commitment {
		return nil, nil, r, errors.New("the record does not match its commitment")
	}
	return data[:saltSize], data[saltSize:], r, nil
}

// sweep erases the data of every record past its retention.
func (s *store) sweep() error {
	return filepath.WalkDir(s.dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(path) != ".json" {
			return err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		r, err := read(path)
		if err != nil || r.Expired || !s.over(r) {
			return err
		}
		r.Expired, r.Sealed, r.Data = true, false, nil
		return write(path, r)
	})
}

func read(path string) (r record, err error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return r, errNotStored
	}
	if err != nil {
		return r, err
	}
	return r, json.Unmarshal(b, &r)
}

// write replaces the file as a whole, so that a crash leaves the old or the
// new one.
func write(path string, r record) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), "new-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(b)
	if err := errors.Join(err, f.Sync(), f.Close()); err != nil {
		return fmt.Errorf("write payload record: %w", err)
	}
	return os.Rename(f.Name(), path)
}

func validCommitment(s string) bool {
	b, err := hex.DecodeString(s)
	return err == nil && len(b) == 32 && hex.EncodeToString(b) == s
}
