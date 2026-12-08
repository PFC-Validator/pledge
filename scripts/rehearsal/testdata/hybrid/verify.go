// Both the patched and stock verifiers use these checks on the same signed headers.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	cmtjson "github.com/cometbft/cometbft/libs/json"
	"github.com/cometbft/cometbft/light"
	"github.com/cometbft/cometbft/types"
)

func check(err error) {
	if err != nil {
		panic(err)
	}
}

func verify(root string, version string, loadPolicy func(chainID string) error) {
	// The seven genesis identities and their voting powers stay fixed in this fixture.
	gen, err := types.GenesisDocFromFile(filepath.Join(root, "net/node0/config/genesis.json"))
	check(err)
	if loadPolicy != nil {
		check(loadPolicy(gen.ChainID))
	}
	vals := make([]*types.Validator, len(gen.Validators))
	for i, v := range gen.Validators {
		vals[i] = types.NewValidator(v.PubKey, v.Power)
	}
	set := types.NewValidatorSet(vals)
	read := func(file string) *types.SignedHeader {
		raw, err := os.ReadFile(filepath.Join(root, file))
		check(err)
		var header types.SignedHeader
		check(cmtjson.Unmarshal(raw, &header))
		return &header
	}
	before, at, after := read("header-before.json"), read("header-at.json"), read("header-after.json")
	if before.ChainID != gen.ChainID || before.Height+1 != at.Height || at.Height+1 != after.Height {
		panic("unexpected chain or heights")
	}
	check(set.VerifyCommit(gen.ChainID, before.Commit.BlockID, before.Height, before.Commit))
	adjacent := func(trusted, next *types.SignedHeader) error {
		return light.VerifyAdjacent(trusted, next, set, time.Hour, next.Time.Add(time.Second), time.Minute)
	}
	check(adjacent(before, at))
	check(set.VerifyCommit(gen.ChainID, at.Commit.BlockID, at.Height, at.Commit))
	check(adjacent(at, after))
	missing := read("missing-pair.json")
	err = adjacent(before, missing)
	if loadPolicy == nil {
		check(err)
	} else if err == nil {
		panic("accepted a stripped companion signature")
	}
	fmt.Printf("%s verified adjacent heights %d, %d and %d; stripped companion verification: %v\n", version, before.Height, at.Height, after.Height, err)
}
