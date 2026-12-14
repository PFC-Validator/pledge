package app_test

import (
	"testing"

	"github.com/cosmos/iavl"
	"github.com/cosmos/iavl/db"
	"github.com/stretchr/testify/require"
)

type pruningLogger struct {
	iavl.Logger
	debug, errors []string
}

func (l *pruningLogger) Debug(msg string, _ ...any) { l.debug = append(l.debug, msg) }
func (l *pruningLogger) Error(msg string, _ ...any) { l.errors = append(l.errors, msg) }

func TestIAVLPruningGap(t *testing.T) {
	log := &pruningLogger{Logger: iavl.NewNopLogger()}
	store := db.NewMemDB()
	tree := iavl.NewMutableTree(store, 0, true, log, iavl.AsyncPruningOption(false))
	t.Cleanup(func() { require.NoError(t, tree.Close()) })
	for v := byte(1); v <= 4; v++ {
		_, err := tree.Set([]byte("key"), []byte{v})
		require.NoError(t, err)
		_, _, err = tree.SaveVersion()
		require.NoError(t, err)
	}
	require.True(t, tree.VersionExists(1))
	// Reproduce an absent historical root in IAVL v1.2.9's s<version><nonce> format.
	require.NoError(t, store.Delete(append([]byte{'s'}, iavl.GetRootKey(2)...)))
	require.NoError(t, tree.DeleteVersionsTo(3))
	require.Empty(t, log.errors)
	require.Contains(t, log.debug, "Skipping missing version while pruning")
	require.False(t, tree.VersionExists(3))
	value, err := tree.GetVersioned([]byte("key"), 4)
	require.NoError(t, err)
	require.Equal(t, []byte{4}, value)
}
