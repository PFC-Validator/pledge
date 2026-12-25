package observe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"cosmossdk.io/log/v2"
)

// Path is where the sidecar serves its observations.
const Path = "/v1/observations"

// maxAnswer bounds the sidecar's answer.
const maxAnswer = 16 << 20

// Handler serves the latest observations of a source to nodes.
func Handler(s Source) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+Path, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(s.Latest())
	})
	return mux
}

// Listen opens "unix:///path" or "http://127.0.0.1:port". The sidecar has no
// authentication, so nothing else is allowed.
func Listen(address string) (net.Listener, error) {
	network, target, err := parseAddress(address)
	if err != nil {
		return nil, err
	}
	if network == "unix" {
		removeStale(target)
	}
	return net.Listen(network, target)
}

// removeStale removes the socket that a killed sidecar left behind. One that
// still answers stays, and so does any other kind of file.
func removeStale(path string) {
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSocket == 0 {
		return
	}
	if conn, err := net.Dial("unix", path); err == nil {
		conn.Close()
		return
	}
	_ = os.Remove(path)
}

// parseAddress accepts only addresses on this machine. A name is refused,
// because resolving it could lead elsewhere.
func parseAddress(address string) (network, target string, err error) {
	if path, ok := strings.CutPrefix(address, "unix://"); ok && strings.HasPrefix(path, "/") {
		return "unix", path, nil
	}
	u, err := url.Parse(address)
	if err != nil {
		return "", "", err
	}
	ip := net.ParseIP(u.Hostname())
	if u.Scheme != "http" || u.Port() == "" || ip == nil || !ip.IsLoopback() || strings.Trim(u.Path, "/") != "" {
		return "", "", fmt.Errorf("sidecar address %q must be unix:///path or http:// with a loopback IP address and a port", address)
	}
	return "tcp", u.Host, nil
}

// sidecar is the node's reader.
type sidecar struct{ client *http.Client }

// NewSidecar returns a reader for the sidecar at the address.
func NewSidecar(address string) (Reader, error) {
	network, target, err := parseAddress(address)
	if err != nil {
		return nil, err
	}
	return sidecar{&http.Client{
		// The dialer ignores the request's host, so neither a redirect nor a
		// proxy setting can lead off this machine.
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, target)
			},
			MaxIdleConns: 1, IdleConnTimeout: time.Minute, DisableCompression: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

func (sidecar) Name() string { return "sidecar" }

func (s sidecar) Read(ctx context.Context) (Observations, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://sidecar"+Path, nil)
	if err != nil {
		return Observations{}, err
	}
	res, err := s.client.Do(req)
	if err != nil {
		return Observations{}, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return Observations{}, fmt.Errorf("the sidecar answered %s", res.Status)
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, maxAnswer+1))
	if err != nil {
		return Observations{}, err
	}
	if len(b) > maxAnswer {
		return Observations{}, errors.New("the sidecar's answer is too large")
	}
	var o Observations
	if err := json.Unmarshal(b, &o); err != nil {
		return Observations{}, err
	}
	for _, l := range o.Lists {
		// Without its own time the list would look as if it was just read.
		if l.ReadAt <= 0 {
			return Observations{}, fmt.Errorf("list %.80q has no read time", l.Source)
		}
	}
	return o, o.Validate()
}

// NewNodeCollector polls the sidecar from a node. The caller starts it.
func NewNodeCollector(logger log.Logger, address string) (*Collector, error) {
	reader, err := NewSidecar(address)
	if err != nil {
		return nil, err
	}
	return NewCollector(logger, 2*time.Second, 2*time.Second, reader)
}
