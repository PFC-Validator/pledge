// Command draw-verify checks a randomness draw from its proof alone. It needs
// no node and no network:
//
//	terrad query randomness proof demo/audit.2026-12.terra1... -o json > proof.json
//	draw-verify -key GROUP_PUBLIC_KEY proof.json
//
// The group public key must come from somewhere other than the proof, such as
// the operators' announcement of the key ceremony. A proof that names its own
// key proves nothing.
//
// A draw over a population that is not on the chain takes it from a file with
// the JSON of a pledge.randomness.v1.Population:
//
//	draw-verify -key GROUP_PUBLIC_KEY -population population.json proof.json
//	draw-verify commit population.json
//
// commit prints the input commitment to request such a draw with.
package main

import (
	"bytes"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"

	"github.com/cosmos/gogoproto/jsonpb"
	"github.com/cosmos/gogoproto/proto"

	"github.com/terra-money/core/v2/x/randomness/types"
)

const usage = "usage: draw-verify -key GROUP_PUBLIC_KEY [-population FILE] PROOF_FILE | commit POPULATION_FILE"

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "draw-verify: NOT VERIFIED:", err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	if len(args) == 2 && args[0] == "commit" {
		p, err := readPopulation(args[1])
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(out, hex.EncodeToString(p.Commitment()))
		return err
	}
	flags := flag.NewFlagSet("draw-verify", flag.ContinueOnError)
	keyHex := flags.String("key", "", "the epoch's group public key in hex, from a source other than the proof")
	population := flags.String("population", "", "file with the population, when the proof has only its commitment")
	if err := flags.Parse(args); err != nil {
		return err
	}
	key, err := hex.DecodeString(*keyHex)
	if err != nil || len(key) == 0 || flags.NArg() != 1 {
		return errors.New(usage)
	}
	proof, err := readProof(flags.Arg(0))
	if err != nil {
		return err
	}
	if *population != "" {
		if proof.Population, err = readPopulation(*population); err != nil {
			return err
		}
	}
	checked, err := proof.Verify(key)
	if err != nil {
		return err
	}
	return print(out, checked)
}

func readJSON(path string, m proto.Message) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := jsonpb.Unmarshal(bytes.NewReader(b), m); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// readProof reads the answer of the Proof query, or the proof inside it.
func readProof(path string) (types.DrawProof, error) {
	var response types.QueryProofResponse
	err := readJSON(path, &response)
	if err == nil {
		return response.Proof, nil
	}
	var proof types.DrawProof
	if readJSON(path, &proof) == nil {
		return proof, nil
	}
	return proof, err
}

func readPopulation(path string) (*types.Population, error) {
	p := new(types.Population)
	if err := readJSON(path, p); err != nil {
		return nil, err
	}
	return p, p.ValidateShape(math.MaxInt32)
}

func print(out io.Writer, p types.DrawProof) error {
	r := p.Request
	fmt.Fprintf(out, "VERIFIED\nchain            %q\ndraw             %q\nepoch and round  %d/%d\nkey ID           %x\ncutoff height    %d\ninput commitment %x\noutput           %x\nseed             %x\n",
		r.ChainId, r.Draw, r.Epoch, r.Round, r.KeyId, r.CutoffHeight, r.InputCommitment, p.Output, p.Seed)
	if p.Key.Simulated {
		fmt.Fprintln(out, "SIMULATED KEY: one operator ran the whole committee and could know this result in advance")
	}
	if p.Population != nil {
		fmt.Fprintf(out, "population       %d members for %q in %q, eligible at height %d\nsample\n",
			p.Population.Count, p.Population.Subject, p.Population.Period, p.Population.EligibilityHeight)
		for _, m := range p.Sample {
			fmt.Fprintf(out, "  %q\n", m)
		}
	} else if r.SamplingRule != 0 {
		fmt.Fprintln(out, "The sample was not checked: the proof has only the commitment of its population. Pass -population.")
	}
	_, err := fmt.Fprintln(out, "Not shown by any proof: that the chain accepted the request below the cutoff height, and that the population was complete. Ask a node or an archive for both.")
	return err
}
