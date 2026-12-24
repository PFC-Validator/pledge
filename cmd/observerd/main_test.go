package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"cosmossdk.io/log/v2"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/voteext/observe"
)

const example = `{
  "listen": "unix:///run/observerd.sock",
  "interval_seconds": 5,
  "prices": [{"source": "fixture/1", "file": "../../x/voteext/observe/testdata/prices.json"}],
  "fixture_lists": [{"source": "demo/list", "file": "../../x/voteext/observe/testdata/list.json", "networks": [{"id": "eip155:1"}]}],
  "sdn_files": [{"source": "demo/ofac", "file": "../../x/voteext/observe/testdata/sdn-synthetic.xml",
                 "digest_file": "../../x/voteext/observe/testdata/sdn-synthetic.xml.sha256",
                 "networks": {"ETH": {"id": "eip155:1"}}, "simulated": true}]
}`

func load(t *testing.T, content string) (config, error) {
	path := filepath.Join(t.TempDir(), "c.json")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return loadConfig(path)
}

func TestConfig(t *testing.T) {
	c, err := load(t, example)
	require.NoError(t, err)
	collector, err := observe.NewCollector(log.NewNopLogger(), time.Hour, time.Minute, c.readers()...)
	require.NoError(t, err)
	collector.ReadOnce(context.Background())
	got := collector.Latest()
	require.Len(t, got.Quotes, 2)
	require.Len(t, got.Lists, 2)
	for _, l := range got.Lists {
		require.True(t, l.Simulated)
		require.NotEmpty(t, l.Records)
	}

	for _, bad := range []string{``, `{}`, `{"interval_seconds": 5, "listne": "x"}`, `{"interval_seconds": -1}`} {
		_, err := load(t, bad)
		require.Error(t, err, bad)
	}
	_, err = loadConfig("missing.json")
	require.Error(t, err)
}
