package main

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/app/keepers"
)

// A message field with the name of a flag that every command has makes the
// binary panic at start-up, whatever command is given.
func TestCommandsOfTheAddedModules(t *testing.T) {
	root, _ := NewRootCmd()
	names := func(path string) map[string]bool {
		cmd, _, err := root.Find([]string{path})
		require.NoError(t, err)
		found := map[string]bool{}
		for _, c := range cmd.Commands() {
			found[c.Name()] = len(c.Commands()) > 0
		}
		return found
	}
	queries := names("query")
	for _, module := range keepers.PledgewayStoreKeys {
		require.True(t, queries[module], module)
	}
}
