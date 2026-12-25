// Command demo funds and collects one invoice, R1, on the chain that
// scripts/pledgeway/localnet runs, and writes what happened to a JSON file.
//
// The buyer owes 100,000 test dollars. The funder advances 95,000 to the
// supplier once the buyer has approved. When the buyer has paid, the community
// treasury receives the servicing fee that the chain asks for, 100 at 10 basis
// points, and the funder the other 99,900. The demo repeats, duplicates and
// interrupts the work along the way, and checks that each payment still
// happens exactly once.
//
//	scripts/pledgeway/localnet up
//	go run ./scripts/pledgeway/demo --out evidence.json
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// evidence is the file. Amounts are in base units: millionths of a dollar.
type evidence struct {
	Passed   bool              `json:"passed"`
	Error    string            `json:"error,omitempty"`
	Started  time.Time         `json:"started"`
	Finished time.Time         `json:"finished"`
	Network  networkEvidence   `json:"network"`
	Terms    map[string]string `json:"terms"`
	// Documents are what the parties signed away from the chain.
	Documents map[string]signed `json:"documents"`
	Steps     []*step           `json:"steps"`
	Balances  []snapshot        `json:"balances"`
	Restart   *restart          `json:"restart,omitempty"`
	Checks    []check           `json:"checks"`
	// State is read from the chain at the end, as its REST interface shows it.
	State map[string]json.RawMessage `json:"state"`
}

type networkEvidence struct {
	ChainID        string            `json:"chain_id"`
	Build          json.RawMessage   `json:"build"`
	GenesisSHA256  string            `json:"genesis_sha256"`
	ModuleVersions map[string]uint64 `json:"module_versions"`
	Denom          string            `json:"denom"`
	DenomExponent  int               `json:"denom_exponent"`
	GasDenom       string            `json:"gas_denom"`
	Accounts       map[string]string `json:"accounts"`
	EscrowAccount  string            `json:"escrow_account"`
}

// step is one transaction.
type step struct {
	Stage       string          `json:"stage"`
	Description string          `json:"description"`
	SignerRole  string          `json:"signer_role"`
	Signer      string          `json:"signer"`
	Type        string          `json:"type"`
	Message     json.RawMessage `json:"message"`
	TxHash      string          `json:"tx_hash"`
	Height      int64           `json:"height"`
	GasUsed     int64           `json:"gas_used"`
	Code        uint32          `json:"code"`
	// Attack marks an attempt that must not move money.
	Attack bool `json:"attack,omitempty"`
	// Refused is the chain's reason, for a transaction or command it refused.
	Refused  string          `json:"refused,omitempty"`
	Response json.RawMessage `json:"response,omitempty"`
	// Balances are those of the money's five places after the step's block.
	Balances balances `json:"balances"`
}

type balances struct {
	Funder     string `json:"funder"`
	Supplier   string `json:"supplier"`
	Collection string `json:"collection"`
	Treasury   string `json:"treasury"`
	Escrow     string `json:"escrow"`
}

// snapshot is every test-dollar balance at one height.
type snapshot struct {
	Stage          string            `json:"stage"`
	Height         int64             `json:"height"`
	Accounts       map[string]string `json:"accounts"`
	Escrow         string            `json:"escrow"`
	VaultAvailable string            `json:"vault_available"`
	VaultReserved  string            `json:"vault_reserved"`
}

type restart struct {
	Signal    string `json:"signal"`
	PIDBefore int    `json:"pid_before"`
	PIDAfter  int    `json:"pid_after"`
	// KilledAt is the last height seen before the kill, and ResumedAt the
	// height at which the node answered again.
	KilledAt  int64 `json:"killed_at_height"`
	ResumedAt int64 `json:"resumed_at_height"`
	// UnreadTx was sent before the kill and its result read only after it.
	UnreadTx string `json:"unread_tx"`
}

type check struct {
	Name     string `json:"name"`
	Expected string `json:"expected"`
	Actual   string `json:"actual"`
	Passed   bool   `json:"passed"`
}

func main() {
	home := flag.String("home", "build/pledgeway-localnet", "home of the localnet chain")
	script := flag.String("localnet", "scripts/pledgeway/localnet", "script that controls the node")
	out := flag.String("out", "", "evidence file (default: evidence.json in --home)")
	flag.Parse()
	if err := run(*home, *script, *out); err != nil {
		fmt.Fprintln(os.Stderr, "demo:", err)
		os.Exit(1)
	}
}

func run(home, script, out string) error {
	home, err := filepath.Abs(home)
	if err != nil {
		return err
	}
	if script, err = filepath.Abs(script); err != nil {
		return err
	}
	if out == "" {
		out = filepath.Join(home, "evidence.json")
	}
	n, err := openNode(home, script)
	if err != nil {
		return err
	}
	defer n.conn.Close()

	d := &demo{node: n, evidence: evidence{Started: time.Now().UTC(), Documents: map[string]signed{}, State: map[string]json.RawMessage{}}}
	failure := d.run(context.Background())
	// A failed run is written too. It shows how far the money got.
	d.Finished = time.Now().UTC()
	d.Passed = failure == nil
	for _, c := range d.Checks {
		d.Passed = d.Passed && c.Passed
	}
	if failure != nil {
		d.Error = failure.Error()
	}
	raw, err := json.MarshalIndent(d.evidence, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(out, append(raw, '\n'), 0o644); err != nil {
		return err
	}
	fmt.Println("evidence", out)
	if failure != nil {
		return failure
	}
	if !d.Passed {
		return fmt.Errorf("a check failed")
	}
	fmt.Printf("%d transactions, %d checks, all as expected\n", len(d.Steps), len(d.Checks))
	return nil
}
