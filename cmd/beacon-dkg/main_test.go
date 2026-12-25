package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/gogoproto/jsonpb"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/randomness/beacon"
	"github.com/terra-money/core/v2/x/randomness/types"
)

// Four contributors run the command. The fourth posts nothing after its deal,
// because its board refuses the write.
func TestCeremony(t *testing.T) {
	dir := t.TempDir()
	path := func(name string, i int) string { return filepath.Join(dir, fmt.Sprintf("%s%d.json", name, i)) }
	args := []string{"group", "-chain", "Pledgeway-test", "-epoch", "1", "-activation", "10", "-interval", "5", "-threshold", "3", "-simulated"}
	for i := range 4 {
		var public bytes.Buffer
		require.NoError(t, run(context.Background(), []string{"keygen", path("contributor", i)}, &public))
		require.Error(t, run(context.Background(), []string{"keygen", path("contributor", i)}, &public), "a key is never overwritten")
		args = append(args, sdk.ConsAddress(fmt.Appendf(nil, "validator%011d", i)).String()+"="+strings.TrimSpace(public.String()))
	}
	var group bytes.Buffer
	require.NoError(t, run(context.Background(), args, &group))
	require.NoError(t, os.WriteFile(path("group", 0), group.Bytes(), 0o644))
	board := filepath.Join(dir, "board")
	require.NoError(t, os.Mkdir(board, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(board, "2-response-3.json"), []byte("{}"), 0o644))

	out, errs := make([]bytes.Buffer, 4), make([]error, 4)
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Go(func() {
			errs[i] = run(context.Background(), []string{"run", "-group", path("group", 0), "-contributor", path("contributor", i),
				"-board", board, "-share", path("share", i), "-wait", "2s"}, &out[i])
		})
	}
	wg.Wait()
	require.ErrorIs(t, errs[3], os.ErrExist)
	var epoch types.Epoch
	require.NoError(t, jsonpb.Unmarshal(bytes.NewReader(out[0].Bytes()), &epoch))
	require.Len(t, epoch.Participants, 3)
	require.True(t, epoch.Key.Simulated)
	checked, err := epoch.Assign("Pledgeway-test")
	require.NoError(t, err)
	require.Equal(t, epoch, checked)
	for i := range 3 {
		require.NoError(t, errs[i])
		require.Equal(t, out[0].String(), out[i].String())
		info, err := os.Stat(path("share", i))
		require.NoError(t, err)
		require.EqualValues(t, 0o600, info.Mode().Perm())
		own := t.TempDir()
		require.NoError(t, os.Rename(path("share", i), filepath.Join(own, "1.json")))
		keys, err := beacon.LoadKeys(own, "Pledgeway-test")
		require.NoError(t, err)
		index, ok := keys.Index(1, epoch.KeyId)
		require.True(t, ok)
		require.EqualValues(t, i, index)
		_, err = beacon.LoadKeys(own, "Pledgeway-2")
		require.Error(t, err)
		require.NoError(t, os.Chmod(filepath.Join(own, "1.json"), 0o640))
		_, err = beacon.LoadKeys(own, "Pledgeway-test")
		require.ErrorContains(t, err, "its owner only")
	}
}
