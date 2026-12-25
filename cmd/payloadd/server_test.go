package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/topics/types"
)

const (
	private = "invoice R1, supplier account 4711"
	path    = "/v1/topics/acme/invoices/payloads"
)

type fakeChain struct {
	topic types.Topic
	err   error
}

func (c *fakeChain) Topic(_ context.Context, id string) (types.Topic, error) {
	if c.err != nil {
		return types.Topic{}, c.err
	}
	if id != c.topic.Id {
		return types.Topic{}, status.Error(codes.NotFound, "not found")
	}
	return c.topic, nil
}

type service struct {
	*testing.T
	chain *fakeChain
	store *store
	url   string
	now   time.Time
}

func account(k *secp256k1.PrivKey) string { return sdk.AccAddress(k.PubKey().Address()).String() }

var publisher, reader, stranger = secp256k1.GenPrivKey(), secp256k1.GenPrivKey(), secp256k1.GenPrivKey()

func start(t *testing.T, sealed bool) *service {
	s := &service{T: t, now: time.Unix(1_000_000, 0), chain: &fakeChain{topic: types.Topic{
		Id: "acme/invoices", Visibility: types.Visibility_VISIBILITY_RESTRICTED, Archive: "https://archive.example",
		Publishers: []string{account(publisher)}, Readers: []string{account(reader)},
	}}}
	clock := func() time.Time { return s.now }
	s.store = &store{dir: t.TempDir(), retain: 24 * time.Hour, now: clock}
	if sealed {
		key := filepath.Join(t.TempDir(), "key")
		require.NoError(t, os.WriteFile(key, []byte(strings.Repeat("ab", 32)+"\n"), 0o600))
		var err error
		s.store.aead, err = loadKey(key)
		require.NoError(t, err)
	}
	web := httptest.NewServer((&server{chainID: "Pledgeway-1", policy: s.chain, store: s.store, maxBytes: 1_024, now: clock}).handler())
	t.Cleanup(web.Close)
	s.url = web.URL
	return s
}

// send signs the request, lets edit spoil it, and decodes the answer.
func (s *service) send(who *secp256k1.PrivKey, method, path string, body []byte, edit func(*http.Request)) (int, map[string]any) {
	s.Helper()
	req, err := http.NewRequest(method, s.url+path, bytes.NewReader(body))
	require.NoError(s, err)
	at := strconv.FormatInt(s.now.Unix(), 10)
	signature, err := who.Sign(requestBytes("Pledgeway-1", method, path, at, body))
	require.NoError(s, err)
	req.Header.Set(headerKey, base64.StdEncoding.EncodeToString(who.PubKey().Bytes()))
	req.Header.Set(headerTime, at)
	req.Header.Set(headerSignature, base64.StdEncoding.EncodeToString(signature))
	if edit != nil {
		edit(req)
	}
	res, err := http.DefaultClient.Do(req)
	require.NoError(s, err)
	defer res.Body.Close()
	out := map[string]any{}
	require.NoError(s, json.NewDecoder(res.Body).Decode(&out))
	if res.StatusCode != http.StatusOK {
		require.NotContains(s, out, "payload")
	}
	return res.StatusCode, out
}

var salt = bytes.Repeat([]byte{7}, saltSize)

func upload(payload string) []byte {
	b, err := json.Marshal(payloadBody{Salt: salt, Payload: []byte(payload)})
	if err != nil {
		panic(err)
	}
	return b
}

func (s *service) stored() string {
	s.Helper()
	code, out := s.send(publisher, "POST", path, upload(private), nil)
	require.Equal(s, http.StatusCreated, code)
	commitment := out["commitment"].(string)
	require.Equal(s, pledgeway.HashHex(append(append([]byte(nil), salt...), private...)), commitment)
	return commitment
}

func (s *service) onDisk() (all string) {
	s.Helper()
	require.NoError(s, filepath.WalkDir(s.store.dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		all += string(b)
		return err
	}))
	return all
}

func TestReaderGetsPayloadUntilRevoked(t *testing.T) {
	for _, sealed := range []bool{true, false} {
		s := start(t, sealed)
		commitment := s.stored()
		clear := base64.StdEncoding.EncodeToString(append(append([]byte(nil), salt...), private...))
		require.Equal(t, !sealed, strings.Contains(s.onDisk(), clear))

		code, out := s.send(reader, "GET", path+"/"+commitment, nil, nil)
		require.Equal(t, http.StatusOK, code)
		require.Equal(t, base64.StdEncoding.EncodeToString([]byte(private)), out["payload"])

		for _, who := range []*secp256k1.PrivKey{stranger, publisher} {
			code, _ = s.send(who, "GET", path+"/"+commitment, nil, nil)
			require.Equal(t, http.StatusForbidden, code)
		}
		s.chain.topic.Denied = []string{account(reader)}
		code, _ = s.send(reader, "GET", path+"/"+commitment, nil, nil)
		require.Equal(t, http.StatusForbidden, code, "denial wins over the reader list")
	}
}

func TestRetentionAnswersWithAGap(t *testing.T) {
	s := start(t, true)
	commitment := s.stored()
	s.now = s.now.Add(24*time.Hour - time.Second)
	code, _ := s.send(reader, "GET", path+"/"+commitment, nil, nil)
	require.Equal(t, http.StatusOK, code)

	s.now = s.now.Add(time.Second)
	want := map[string]any{"gap": true, "commitment": commitment, "stored_at": 1_000_000.0, "archive": "https://archive.example"}
	for range 2 {
		code, out := s.send(reader, "GET", path+"/"+commitment, nil, nil)
		require.Equal(t, http.StatusGone, code)
		require.Equal(t, want, out)
		code, out = s.send(publisher, "POST", path, upload(private), nil)
		require.Equal(t, http.StatusGone, code, "sending it again does not bring it back")
		require.Equal(t, want, out)
		require.NoError(t, s.store.sweep())
		require.NotContains(t, s.onDisk(), `"data"`)
	}
	code, _ = s.send(stranger, "GET", path+"/"+commitment, nil, nil)
	require.Equal(t, http.StatusForbidden, code)
	code, _ = s.send(reader, "GET", path+"/"+strings.Repeat("0", 64), nil, nil)
	require.Equal(t, http.StatusNotFound, code)
}

func TestUploadRules(t *testing.T) {
	s := start(t, true)
	require.Equal(t, s.stored(), s.stored())
	for name, c := range map[string]struct {
		who  *secp256k1.PrivKey
		body []byte
		want int
	}{
		"reader":     {reader, upload("x"), http.StatusForbidden},
		"no salt":    {publisher, []byte(`{"payload":"eA=="}`), http.StatusBadRequest},
		"not JSON":   {publisher, []byte("x"), http.StatusBadRequest},
		"over limit": {publisher, upload(strings.Repeat("x", 1_024)), http.StatusRequestEntityTooLarge},
	} {
		code, _ := s.send(c.who, "POST", path, c.body, nil)
		require.Equal(t, c.want, code, name)
	}
	s.chain.topic.Visibility = types.Visibility_VISIBILITY_PUBLIC
	code, _ := s.send(publisher, "POST", path, upload("x"), nil)
	require.Equal(t, http.StatusConflict, code)
}

func TestUnprovenCallers(t *testing.T) {
	s := start(t, true)
	get := path + "/" + s.stored()
	for name, edit := range map[string]func(*http.Request){
		"unsigned": func(r *http.Request) { r.Header = http.Header{} },
		"another key": func(r *http.Request) {
			r.Header.Set(headerKey, base64.StdEncoding.EncodeToString(stranger.PubKey().Bytes()))
		},
		"another time":    func(r *http.Request) { r.Header.Set(headerTime, strconv.FormatInt(s.now.Unix()+1, 10)) },
		"another payload": func(r *http.Request) { r.URL.Path = path + "/" + strings.Repeat("0", 64) },
	} {
		code, _ := s.send(reader, "GET", get, nil, edit)
		require.Equal(t, http.StatusUnauthorized, code, name)
	}
	// A captured request is useless after a minute.
	at := s.now
	code, _ := s.send(reader, "GET", get, nil, func(*http.Request) { s.now = at.Add(maxSkew + time.Second) })
	require.Equal(t, http.StatusUnauthorized, code)
}

// Without the chain's answer nobody is let in.
func TestChainUnavailable(t *testing.T) {
	s := start(t, true)
	get := path + "/" + s.stored()
	s.chain.err = errors.New("connection refused")
	code, _ := s.send(reader, "GET", get, nil, nil)
	require.Equal(t, http.StatusServiceUnavailable, code)
	s.chain.err = nil
	code, _ = s.send(reader, "GET", strings.Replace(get, "invoices", "other", 1), nil, nil)
	require.Equal(t, http.StatusForbidden, code)
}

func TestSealedRecordCannotBeMoved(t *testing.T) {
	s := start(t, true)
	commitment := s.stored()
	from, to := s.store.path("acme/invoices", commitment), s.store.path("acme/other", commitment)
	require.NoError(t, os.MkdirAll(filepath.Dir(to), 0o700))
	require.NoError(t, os.Rename(from, to))
	_, _, _, err := s.store.get("acme/other", commitment)
	require.Error(t, err)
}
