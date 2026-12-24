package observe

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"cosmossdk.io/log/v2"
	"github.com/cosmos/cosmos-sdk/types/bech32"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
)

var networks = []Network{{ID: "eip155:1"}, {ID: "eip155:137"}}

func sdn(file string) SDNFile {
	return SDNFile{Source: "test/sdn", File: file, DigestFile: file + ".sha256", Networks: map[string]Network{"ETH": {ID: "eip155:1"}}, Simulated: true}
}

func read(t *testing.T, r Reader) Observations {
	o, err := r.Read(context.Background())
	require.NoError(t, err)
	return o
}

func TestFixtureList(t *testing.T) {
	list := func(file string) List {
		return read(t, FixtureList{Source: "test/list", File: "testdata/" + file, Networks: networks}).Lists[0]
	}
	a, b := list("list.json"), list("list-reordered.json")
	require.Equal(t, a.Records, b.Records, "neither order, case nor repeats matter")
	require.Equal(t, map[string]int{"solana:mainnet": 1}, a.Skipped)
	require.True(t, a.Simulated)
	require.EqualValues(t, 7, a.Publication)
	require.Len(t, a.Records, 3)
	// The same bytes on two networks are two wallets.
	require.Equal(t, a.Records[0].Address, a.Records[2].Address)
	require.Equal(t, []string{"eip155:1", "eip155:137"}, []string{a.Records[0].Network, a.Records[2].Network})
}

func TestSDNFile(t *testing.T) {
	a := read(t, sdn("testdata/sdn-synthetic.xml")).Lists[0]
	b := read(t, sdn("testdata/sdn-synthetic-reordered.xml")).Lists[0]
	require.Equal(t, a.Records, b.Records)
	require.NotEqual(t, a.Digest, b.Digest)
	require.EqualValues(t, 20261105, a.Publication)
	require.Equal(t, map[string]int{"XBT": 1}, a.Skipped)
	require.Equal(t, []Record{
		{Network: "eip155:1", Address: hexBytes(strings.Repeat("22", 20)), ID: "900001", Category: "SDN"},
		{Network: "eip155:1", Address: hexBytes(strings.Repeat("cd", 20)), ID: "900003", Category: "SDN"},
	}, a.Records)
}

func hexBytes(s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil {
		panic(err)
	}
	return b
}

func TestBadSDNFiles(t *testing.T) {
	good, err := os.ReadFile("testdata/sdn-synthetic.xml")
	require.NoError(t, err)
	replaced := func(old, with string) string {
		require.Contains(t, string(good), old)
		return strings.Replace(string(good), old, with, 1)
	}
	entry := string(good[strings.Index(string(good), "  <sdnEntry>"):strings.Index(string(good), "</sdnEntry>")]) + "</sdnEntry>\n"
	for name, content := range map[string]string{
		"cut off":             string(good[:len(good)-200]),
		"cut between entries": string(good[:strings.LastIndex(string(good), "  <sdnEntry>")]) + "</sdnList>",
		"entry missing":       replaced(entry, ""),
		"other count":         replaced("<Record_Count>3<", "<Record_Count>4<"),
		"no count":            replaced("<Record_Count>3</Record_Count>", ""),
		"bad date":            replaced("11/05/2026", "2026-11-05"),
		"bad address":         replaced("0x2222", "0xzz22"),
		"other element":       replaced("<sdnEntry>", "<newEntry>"),
		"other document":      "<html></html>",
		"empty":               "",
		"not XML":             "error 503",
	} {
		t.Run(name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "sdn.xml")
			digest := sha256.Sum256([]byte(content))
			require.NoError(t, os.WriteFile(file, []byte(content), 0o600))
			require.NoError(t, os.WriteFile(file+".sha256", []byte(hex.EncodeToString(digest[:])), 0o600))
			_, err := sdn(file).Read(context.Background())
			require.Error(t, err)
		})
	}

	file := filepath.Join(t.TempDir(), "sdn.xml")
	require.NoError(t, os.WriteFile(file, good, 0o600))
	_, err = sdn(file).Read(context.Background())
	require.ErrorIs(t, err, os.ErrNotExist, "no digest")
	require.NoError(t, os.WriteFile(file+".sha256", []byte(strings.Repeat("0", 64)), 0o600))
	_, err = sdn(file).Read(context.Background())
	require.ErrorContains(t, err, "digest")
	require.NoError(t, os.WriteFile(file+".sha256", nil, 0o600))
	_, err = sdn(file).Read(context.Background())
	require.ErrorContains(t, err, "digest")
}

func TestBadFixtures(t *testing.T) {
	for _, content := range []string{
		``, `{`, `[]`, `{"quotes": [{"base": "A", "quote": "B", "price": 1, "observed_at": "soon"}]}`,
		`{"quotes": [{"base": "", "quote": "B", "price": 1, "observed_at": 1}]}`,
		`{"quotes": [{"base": "A", "quote": "B", "price": 1, "observed_at": 1, "extra": 1}]}`,
		`{"quotes": [{"base": "A", "quote": "B", "price": 1, "observed_at": 1}, {"base": "A", "quote": "B", "price": 2, "observed_at": 1}]}`,
		`{"quotes": []} {"quotes": []}`,
	} {
		file := filepath.Join(t.TempDir(), "f.json")
		require.NoError(t, os.WriteFile(file, []byte(content), 0o600))
		_, err := FixturePrices{Source: "f", File: file}.Read(context.Background())
		require.Error(t, err, content)
	}
	record := `{"network": "eip155:1", "address": "0x1111111111111111111111111111111111111111", "id": "r", "category": "a"}`
	for _, content := range []string{
		`{"publication": 1, "count": 2, "records": [` + record + `]}`,
		`{"publication": 1, "records": []}`,
		`{"publication": 0, "count": 0, "records": []}`,
		`{"publication": 1, "count": 1, "records": [` + strings.Replace(record, "0x11", "0x", 1) + `]}`,
		`{"publication": 1, "count": 2, "records": [` + record + `,` + strings.Replace(record, `"a"`, `"b"`, 1) + `]}`,
		`{"publication": 1, "count": 1, "records": [` + strings.Replace(record, `"r"`, `""`, 1) + `]}`,
	} {
		file := filepath.Join(t.TempDir(), "f.json")
		require.NoError(t, os.WriteFile(file, []byte(content), 0o600))
		_, err := FixtureList{Source: "f", File: file, Networks: networks}.Read(context.Background())
		require.Error(t, err, content)
	}
}

func TestCosmosAddress(t *testing.T) {
	n := Network{ID: "cosmos:Pledgeway-1", Prefix: "terra"}
	wallet, err := bech32.ConvertAndEncode("terra", hexBytes("000102030405060708090a0b0c0d0e0f10111213"))
	require.NoError(t, err)
	a, err := n.Parse(wallet)
	require.NoError(t, err)
	b, err := n.Parse(strings.ToUpper(wallet))
	require.NoError(t, err)
	require.Equal(t, a, b)
	require.Equal(t, hexBytes("000102030405060708090a0b0c0d0e0f10111213"), a)
	_, err = Network{ID: n.ID, Prefix: "osmo"}.Parse(wallet)
	require.Error(t, err)
	_, err = Network{ID: "bip122:x"}.Parse(wallet)
	require.Error(t, err)
}

// scripted is a reader whose answer the test sets.
type scripted struct {
	name string
	read func(context.Context) (Observations, error)
}

func (s *scripted) Name() string                                   { return s.name }
func (s *scripted) Read(ctx context.Context) (Observations, error) { return s.read(ctx) }

func quotes(source, price string) func(context.Context) (Observations, error) {
	return func(context.Context) (Observations, error) {
		return Observations{Quotes: []Quote{{Source: source, Base: "A", Quote: "B", Price: price, ObservedAt: 5}}}, nil
	}
}

func TestCollectorKeepsTheLastGoodResult(t *testing.T) {
	a, b := &scripted{name: "a", read: quotes("a", "1")}, &scripted{name: "b", read: quotes("b", "2")}
	c, err := NewCollector(log.NewNopLogger(), time.Hour, 20*time.Millisecond, a, b)
	require.NoError(t, err)
	require.Empty(t, c.Latest().Quotes)
	c.ReadOnce(context.Background())
	want := c.Latest()
	require.Len(t, want.Quotes, 2)

	for name, fail := range map[string]func(context.Context) (Observations, error){
		"error":  func(context.Context) (Observations, error) { return Observations{}, errors.New("down") },
		"panic":  func(context.Context) (Observations, error) { panic("bug") },
		"hang":   func(ctx context.Context) (Observations, error) { <-ctx.Done(); return Observations{}, ctx.Err() },
		"clash":  quotes("b", "9"),
		"broken": quotes("", "9"),
	} {
		a.read = fail
		c.ReadOnce(context.Background())
		require.Equal(t, want, c.Latest(), name)
	}
	a.read = quotes("a", "3")
	c.ReadOnce(context.Background())
	require.Equal(t, "3", c.Latest().Quotes[0].Price)
	require.Equal(t, "1", want.Quotes[0].Price, "a published result never changes")

	registry := prometheus.NewRegistry()
	require.NoError(t, registry.Register(c))
	families, err := registry.Gather()
	require.NoError(t, err)
	require.Len(t, families, 3)

	_, err = NewCollector(log.NewNopLogger(), time.Hour, time.Hour, a, a)
	require.Error(t, err)
}

func TestHangingReaderHoldsUpNoOther(t *testing.T) {
	stuck := &scripted{name: "stuck", read: func(ctx context.Context) (Observations, error) { <-ctx.Done(); return Observations{}, ctx.Err() }}
	c, err := NewCollector(log.NewNopLogger(), time.Millisecond, time.Hour, stuck, &scripted{name: "b", read: quotes("b", "2")})
	require.NoError(t, err)
	c.Start()
	require.Eventually(t, func() bool { return len(c.Latest().Quotes) == 1 }, 5*time.Second, time.Millisecond)
	c.Close()
}

// The node reads through the socket, keeps its cache while the sidecar is
// gone, and picks up again after it restarts.
func TestSidecarRestart(t *testing.T) {
	dir, err := os.MkdirTemp("", "observe")
	require.NoError(t, err)
	defer os.RemoveAll(dir)
	address := "unix://" + dir + "/s.sock"
	publisher, err := NewCollector(log.NewNopLogger(), time.Hour, time.Hour,
		FixturePrices{Source: "p", File: "testdata/prices.json"}, sdn("testdata/sdn-synthetic.xml"))
	require.NoError(t, err)
	publisher.ReadOnce(context.Background())

	serve := func() *http.Server {
		l, err := Listen(address)
		require.NoError(t, err)
		s := &http.Server{Handler: Handler(publisher)}
		go func() { _ = s.Serve(l) }()
		return s
	}
	reader, err := NewSidecar(address)
	require.NoError(t, err)
	node, err := NewCollector(log.NewNopLogger(), time.Hour, time.Second, reader)
	require.NoError(t, err)
	node.ReadOnce(context.Background())
	require.Empty(t, node.Latest().Quotes, "the sidecar is not up yet")

	s := serve()
	node.ReadOnce(context.Background())
	require.Equal(t, publisher.Latest(), node.Latest())
	require.NoError(t, s.Close())
	node.ReadOnce(context.Background())
	require.Equal(t, publisher.Latest(), node.Latest())
	_, err = reader.Read(context.Background())
	require.Error(t, err)

	// A sidecar that was killed leaves its socket behind.
	l, err := net.Listen("unix", dir+"/s.sock")
	require.NoError(t, err)
	l.(*net.UnixListener).SetUnlinkOnClose(false)
	require.NoError(t, l.Close())
	s = serve()
	defer s.Close()
	_, err = reader.Read(context.Background())
	require.NoError(t, err)
	_, err = Listen(address)
	require.Error(t, err, "a running sidecar keeps its socket")
}

func TestBadSidecarAnswers(t *testing.T) {
	list := List{Source: "l", Parser: "p", Publication: 1, Digest: make([]byte, 32), ReadAt: 5}
	encode := func(o Observations) string {
		b, err := json.Marshal(o)
		require.NoError(t, err)
		return string(b)
	}
	unread, twoOfOne, short := list, list, list
	unread.ReadAt = 0
	twoOfOne.Records = []Record{{Network: "n", Address: []byte{2}, ID: "b", Category: "c"}, {Network: "n", Address: []byte{1}, ID: "b", Category: "c"}}
	short.Digest = short.Digest[:5]
	many := Observations{}
	for range MaxQuotes + 1 {
		many.Quotes = append(many.Quotes, Quote{Source: strings.Repeat("x", len(many.Quotes)+1), Base: "a", Quote: "b", Price: "1"})
	}
	for name, answer := range map[string]http.HandlerFunc{
		"not JSON":  func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("<html>")) },
		"cut off":   func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"quotes":[`)) },
		"failure":   func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(500) },
		"redirect":  func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "http://192.0.2.1/", 302) },
		"too large": func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(make([]byte, maxAnswer+1)) },
		"no read time": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(encode(Observations{Lists: []List{unread}})))
		},
		"unsorted list": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(encode(Observations{Lists: []List{twoOfOne}})))
		},
		"short digest": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(encode(Observations{Lists: []List{short}})))
		},
		"same list twice": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(encode(Observations{Lists: []List{list, list}})))
		},
		"too many quotes": func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(encode(many))) },
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(answer)
			defer server.Close()
			reader, err := NewSidecar(server.URL)
			require.NoError(t, err)
			_, err = reader.Read(context.Background())
			require.Error(t, err)
		})
	}
}

func TestSidecarStaysOnThisMachine(t *testing.T) {
	for _, address := range []string{"", "unix://relative", "http://example.com:80", "http://localhost:80", "http://10.0.0.1:80", "http://0.0.0.0:80", "http://127.0.0.1", "https://127.0.0.1:80", "http://127.0.0.1:80/x"} {
		_, err := NewSidecar(address)
		require.Error(t, err, address)
		_, err = Listen(address)
		require.Error(t, err, address)
	}
	for _, address := range []string{"unix:///run/x.sock", "http://127.0.0.1:80", "http://[::1]:80/"} {
		_, err := NewSidecar(address)
		require.NoError(t, err, address)
	}
}
