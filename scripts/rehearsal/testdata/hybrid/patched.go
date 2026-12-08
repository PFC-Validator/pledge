//go:build !stock

package main

import (
	"os"
	"path/filepath"

	"github.com/cometbft/cometbft/types"
)

func main() {
	root := os.Args[1]
	verify(root, "patched v0.40.1", func(chainID string) error {
		return types.LoadHybridCheckpoint(chainID, filepath.Join(root, "enrollment.json"), os.Args[2])
	})
}
