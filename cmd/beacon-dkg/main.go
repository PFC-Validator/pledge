// Command beacon-dkg makes the threshold key of a randomness epoch. Every
// validator that takes part runs it on its own machine, over a directory they
// share. No one ever holds the whole key.
//
//	beacon-dkg keygen contributor.json
//	beacon-dkg group -chain Pledgeway-1 -epoch 1 -activation 5000 -interval 10 -threshold 3 \
//	    terravalcons1...=PUBLIC_KEY terravalcons1...=PUBLIC_KEY ... > group.json
//	beacon-dkg run -group group.json -contributor contributor.json -board /shared/empty-dir -share share-1.json > epoch.json
//
// keygen prints the public key. One contributor runs group and hands the file
// to all of them, who read it before they run. Everyone then starts run within
// the time that -wait gives each phase. epoch.json is the epoch of a
// MsgRegisterEpoch, and share-1.json belongs in the validator's key directory.
//
// Someone who runs several contributors alone, for a test network, must pass
// -simulated to group: every reader of a draw is then told.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/gogoproto/jsonpb"

	"github.com/terra-money/core/v2/app/config"
	"github.com/terra-money/core/v2/x/randomness/beacon"
	"github.com/terra-money/core/v2/x/randomness/ceremony"
)

const usage = "usage: beacon-dkg keygen FILE | group FLAGS VALIDATOR=PUBLIC_KEY... | run FLAGS"

type contributorFile struct {
	Secret string `json:"secret_key"`
	Public string `json:"public_key"`
}

func main() {
	sdk.GetConfig().SetBech32PrefixForConsensusNode(config.AccountAddressPrefix+"valcons", config.AccountAddressPrefix+"valconspub")
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "beacon-dkg:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	switch args[0] {
	case "keygen":
		return keygen(args[1:], out)
	case "group":
		return group(args[1:], out)
	case "run":
		return contribute(ctx, args[1:], out)
	}
	return errors.New(usage)
}

func keygen(args []string, out io.Writer) error {
	if len(args) != 1 {
		return errors.New(usage)
	}
	secret, public, err := ceremony.NewContributor()
	if err != nil {
		return err
	}
	b, err := json.MarshalIndent(contributorFile{secret, public}, "", "  ")
	if err != nil {
		return err
	}
	if err := beacon.WriteSecret(args[0], append(b, '\n')); err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, public)
	return err
}

func group(args []string, out io.Writer) error {
	flags := flag.NewFlagSet("group", flag.ContinueOnError)
	chain := flags.String("chain", "", "chain ID")
	epoch := flags.Uint64("epoch", 0, "epoch number")
	activation := flags.Int64("activation", 0, "activation height, a cutoff of the epoch before")
	interval := flags.Uint("interval", 0, "blocks between cutoffs")
	threshold := flags.Uint("threshold", 0, "shares that make a signature")
	simulated := flags.Bool("simulated", false, "one operator runs the contributors")
	if err := flags.Parse(args); err != nil {
		return err
	}
	g := ceremony.Group{
		ChainID: *chain, Epoch: *epoch, ActivationHeight: *activation, RoundInterval: uint32(*interval),
		Threshold: uint32(*threshold), Simulated: *simulated, Session: ceremony.NewSession(),
	}
	for i, arg := range flags.Args() {
		validator, public, ok := strings.Cut(arg, "=")
		if !ok {
			return errors.New(usage)
		}
		g.Members = append(g.Members, ceremony.Member{Index: uint32(i), Validator: validator, PublicKey: public})
	}
	if err := g.Validate(); err != nil {
		return err
	}
	encoder := json.NewEncoder(out)
	encoder.SetIndent("", "  ")
	return encoder.Encode(g)
}

func contribute(ctx context.Context, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("run", flag.ContinueOnError)
	groupPath := flags.String("group", "", "file from the group command")
	contributorPath := flags.String("contributor", "", "file from the keygen command")
	board := flags.String("board", "", "directory shared by the contributors, empty at the start")
	share := flags.String("share", "", "where to write the secret share")
	wait := flags.Duration("wait", 10*time.Minute, "longest time for each of the four phases")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *board == "" || *share == "" {
		return errors.New("run needs -board and -share")
	}
	b, err := os.ReadFile(*groupPath)
	if err != nil {
		return err
	}
	var g ceremony.Group
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(&g); err != nil {
		return fmt.Errorf("%s: %w", *groupPath, err)
	}
	if b, err = beacon.ReadSecret(*contributorPath); err != nil {
		return err
	}
	var self contributorFile
	if json.Unmarshal(b, &self) != nil {
		return fmt.Errorf("%s is not a contributor file", *contributorPath)
	}
	epoch, err := ceremony.Run(ctx, g, self.Secret, ceremony.Dir(*board), *wait, func(k beacon.KeyFile) error { return k.Save(*share) })
	if err != nil {
		return err
	}
	if err := (&jsonpb.Marshaler{OrigName: true, Indent: "  "}).Marshal(out, &epoch); err != nil {
		return err
	}
	_, err = fmt.Fprintln(out)
	return err
}
