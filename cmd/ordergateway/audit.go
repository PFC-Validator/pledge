package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/cmd/ordergateway/entry"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// kept is what a client keeps of a request: the bytes it sent and the receipts
// it got. The bytes are those of an entry.Request and of entry.SignedReceipt.
type kept struct {
	Request  []byte   `json:"request"`
	Receipts [][]byte `json:"receipts"`
}

// finding is something that an honest gateway would not have done, or that
// needs a look. Proof means that signed statements alone show it.
type finding struct {
	Request string `json:"request,omitempty"`
	Kind    string `json:"kind"`
	Detail  string `json:"detail"`
	Proof   bool   `json:"proof"`
}

const (
	foundForged    = "forged"    // the receipt is not the gateway's
	foundAltered   = "altered"   // the receipt is for something else than was signed
	foundConflict  = "conflict"  // two receipts contradict each other
	foundRewritten = "rewritten" // the log no longer has what a receipt says
	foundDropped   = "dropped"   // acknowledged, never brought to the chain, too late now
	foundFalse     = "false"     // the chain does not have the outcome
	foundSpoiled   = "spoiled"   // the relay made the transaction fail
	foundOvertaken = "overtaken" // a later request reached the chain first
)

// auditor compares a client's receipts with the gateway's log and the chain.
type auditor struct {
	keys  entry.KeySet
	rules entry.Rules
	node  *node
	topic string
	// log reads a part of the gateway's log.
	log func(ctx context.Context, q entry.Queue, after uint64) (entry.SignedHead, []entry.LogEntry, error)
}

type audited struct {
	signed   entry.Signed
	receipts []entry.Receipt
	received *entry.Receipt
	opened   int64
}

func (a auditor) run(ctx context.Context, cases []kept) (out []finding, err error) {
	add := func(q entry.Signed, kind string, proof bool, format string, args ...any) {
		out = append(out, finding{Request: q.Key(), Kind: kind, Proof: proof, Detail: fmt.Sprintf(format, args...)})
	}
	head, err := a.node.head(ctx)
	if err != nil {
		return nil, err
	}
	var all []*audited
	var genuine []entry.Receipt
	for i, k := range cases {
		q, err := a.rules.Check(k.Request)
		if err != nil {
			return nil, fmt.Errorf("request %d: %w", i, err)
		}
		c := &audited{signed: q}
		for _, b := range k.Receipts {
			var r entry.SignedReceipt
			err := pledgeway.DecodeCanonical(b, &r)
			if err == nil {
				err = a.keys.VerifyReceipt(r)
			}
			if err != nil {
				add(q, foundForged, false, "%v", err)
				continue
			}
			genuine = append(genuine, r.Receipt)
			if err := q.Matches(r.Receipt); err != nil {
				add(q, foundAltered, false, "%v", err)
				continue
			}
			c.receipts = append(c.receipts, r.Receipt)
			if r.Receipt.Received != nil {
				c.received = &r.Receipt
			}
		}
		all = append(all, c)
	}
	for i, r := range genuine {
		for _, other := range genuine[:i] {
			if entry.Contradicts(r, other) {
				out = append(out, finding{Request: r.Signer + "/" + r.RequestId, Kind: foundConflict, Proof: true,
					Detail: fmt.Sprintf("two receipts for position %d of the %s queue contradict each other", r.Sequence, queueNames[r.Queue])})
			}
		}
	}
	for _, q := range queues {
		if err := a.compare(ctx, q, all, add); err != nil {
			return out, err
		}
	}
	for _, c := range all {
		if err := a.outcome(ctx, head, c, add); err != nil {
			return out, err
		}
	}
	slices.SortStableFunc(all, func(x, y *audited) int {
		if x.received == nil || y.received == nil {
			return 0
		}
		return cmp.Or(cmp.Compare(x.received.Queue, y.received.Queue), cmp.Compare(x.received.Sequence, y.received.Sequence))
	})
	for i, late := range all {
		for _, first := range all[:i] {
			// Somebody else may have sent the later one, so this is no proof.
			if first.received != nil && late.received != nil && first.received.Queue == late.received.Queue && late.opened > 0 && first.opened > late.opened {
				add(late.signed, foundOvertaken, false, "position %d is at height %d and position %d at height %d",
					late.received.Sequence, late.opened, first.received.Sequence, first.opened)
			}
		}
	}
	return out, nil
}

// compare reads a queue's whole log and looks for the receipts in it.
func (a auditor) compare(ctx context.Context, q entry.Queue, all []*audited, add adder) error {
	want := map[uint64][]*audited{}
	for _, c := range all {
		if c.received != nil && c.received.Queue == q {
			want[c.received.Sequence] = append(want[c.received.Sequence], c)
		}
	}
	if len(want) == 0 {
		return nil
	}
	first, entries, err := a.log(ctx, q, 0)
	if err != nil {
		return err
	}
	if err := a.keys.VerifyHead(first); err != nil {
		return fmt.Errorf("the head of the %s queue: %w", queueNames[q], err)
	}
	var after uint64
	var last []byte
	for len(entries) > 0 && after < first.Head.Sequence {
		if e := entries[0]; e.Gateway != a.keys.Gateway || e.ChainId != a.rules.ChainID || e.Market != a.rules.Market || e.Queue != q {
			return fmt.Errorf("the gateway shows another log for the %s queue", queueNames[q])
		}
		entries = entries[:min(uint64(len(entries)), first.Head.Sequence-after)]
		if last, err = entry.ReadLog(after, last, entries); err != nil {
			return err
		}
		for _, e := range entries {
			hash, err := e.Hash()
			if err != nil {
				return err
			}
			for _, c := range want[e.Sequence] {
				if !bytes.Equal(hash, c.received.Received.Entry) {
					add(c.signed, foundRewritten, true, "position %d of the %s queue now has digest %x", e.Sequence, queueNames[q], e.Digest)
				}
			}
			delete(want, e.Sequence)
		}
		after += uint64(len(entries))
		if after < first.Head.Sequence {
			if _, entries, err = a.log(ctx, q, after); err != nil {
				return err
			}
		}
	}
	if after != first.Head.Sequence || !bytes.Equal(last, first.Head.Entry) {
		return fmt.Errorf("the log of the %s queue does not lead to its signed head", queueNames[q])
	}
	for at, missing := range want {
		for _, c := range missing {
			add(c.signed, foundRewritten, true, "the signed head of the %s queue is %d and the receipt is for position %d", queueNames[q], first.Head.Sequence, at)
		}
	}
	return nil
}

// outcome compares what the gateway said with what the chain has.
func (a auditor) outcome(ctx context.Context, head clock, c *audited, add adder) error {
	var said *entry.Outcome
	for _, r := range c.receipts {
		if r.Outcome != nil {
			said = r.Outcome
		}
	}
	if said != nil && said.TxHash != "" {
		tx, err := a.node.find(ctx, said.TxHash)
		if err != nil {
			return err
		}
		refused := said.State == entry.State_STATE_REFUSED
		switch {
		case tx == nil:
			add(c.signed, foundFalse, false, "the chain has no transaction %s", said.TxHash)
			return nil
		case !carries(*tx, said.TxHash, c.signed):
			add(c.signed, foundFalse, false, "transaction %s does not have the request", said.TxHash)
			return nil
		// A command's outcome is in the topic and not in the transaction.
		case !command(c.signed) && (tx.height != said.Height || (tx.code != 0) != refused):
			add(c.signed, foundFalse, false, "transaction %s ended with %s at height %d", said.TxHash, *tx, tx.height)
		case refused && c.signed.Kind != entry.KindCancel && relayAtFault(*tx):
			add(c.signed, foundSpoiled, false, "transaction %s failed because of the relay: %s", said.TxHash, *tx)
		}
	}
	if command(c.signed) {
		return a.settlement(ctx, head, c, said, add)
	}
	if c.signed.Kind == entry.KindCancel {
		return a.cancelled(ctx, c, said, add)
	}
	if c.signed.Kind == entry.KindSettle {
		settled, _, err := a.node.trade(ctx, c.signed.Request.Settle.Terms.AcceptId)
		if err != nil {
			return err
		}
		if settled == 0 && c.received != nil && silent(said) && head.passed(c.signed.Deadline) {
			add(c.signed, foundDropped, true, "acknowledged, never settled, and past its deadline%s", excuse(said))
		}
		return nil
	}
	opened, _, err := a.node.opened(ctx, c.signed.DigestHex())
	if err != nil {
		return err
	}
	c.opened = opened
	switch {
	case opened > 0 && said != nil && said.State == entry.State_STATE_EXPIRED, opened == 0 && said != nil && said.State == entry.State_STATE_ACCEPTED:
		add(c.signed, foundFalse, false, "the gateway says %s and the chain opened it at height %d", stateName(said.State), opened)
	case opened == 0 && c.received != nil && silent(said) && head.passed(c.signed.Deadline):
		add(c.signed, foundDropped, true, "acknowledged at %s and never on the chain, which is past the deadline (height %d, unix time %d)%s",
			time.UnixMilli(c.received.UnixMs).UTC().Format(time.RFC3339), c.signed.Deadline.Height, c.signed.Deadline.UnixTime, excuse(said))
	}
	return nil
}

// excuse is the reason that a gateway gives for sending nothing. An honest one
// can have such a reason, so a reader has to see it.
func excuse(said *entry.Outcome) string {
	if said == nil || said.Reason == "" {
		return ""
	}
	return fmt.Sprintf(". The gateway says: %s", said.Reason)
}

// silent reports whether a gateway shows no transaction for how a request
// ended. Its word alone excuses nothing.
func silent(said *entry.Outcome) bool { return said == nil || said.TxHash == "" }

func command(q entry.Signed) bool {
	return q.Kind == entry.KindSettle && q.Request.Settle.Terms.AcceptId == ""
}

// carries reports whether a transaction has a request in it.
func carries(tx result, hash string, q entry.Signed) bool {
	switch {
	case q.Kind == entry.KindCancel:
		return hash == hashOf(q.Request.Cancel.Tx)
	case q.Kind == entry.KindPlace:
		return bytes.Contains(tx.tx, q.Request.Place.Signature)
	case command(q):
		return bytes.Contains(tx.tx, []byte(q.DigestHex()))
	}
	return bytes.Contains(tx.tx, []byte(q.Request.Settle.Terms.AcceptId))
}

// relayAtFault reports a failure that the relay's own transaction caused, by
// too little gas or by what else it put into it.
func relayAtFault(r result) bool {
	return r.messages != 1 ||
		r.is(sdkerrors.ErrOutOfGas, sdkerrors.ErrWrongSequence, sdkerrors.ErrInsufficientFee, sdkerrors.ErrInsufficientFunds, sdkerrors.ErrTxTimeoutHeight)
}

type adder = func(entry.Signed, string, bool, string, ...any)

// settlement compares a batch settlement with its command on the topic.
func (a auditor) settlement(ctx context.Context, head clock, c *audited, said *entry.Outcome, add adder) error {
	got, _, err := a.node.command(ctx, a.topic, c.signed.DigestHex())
	if err != nil {
		return err
	}
	if got == nil {
		if c.received != nil && silent(said) && head.passed(c.signed.Deadline) {
			add(c.signed, foundDropped, true, "acknowledged, never on the topic, and past its deadline%s", excuse(said))
		}
		return nil
	}
	if o, closed := commandOutcome(*got); said != nil && (!closed || o.State != said.State) {
		add(c.signed, foundFalse, false, "the gateway says %s and the topic has the command as %s", stateName(said.State), got.State)
	}
	return nil
}

// cancelled looks at a cancel. The client's own later transactions can make
// one useless, so a gateway is at fault only when the account did not move.
func (a auditor) cancelled(ctx context.Context, c *audited, said *entry.Outcome, add adder) error {
	if c.received == nil || !silent(said) {
		return nil
	}
	tx, err := a.node.find(ctx, hashOf(c.signed.Request.Cancel.Tx))
	if err != nil || tx != nil {
		return err
	}
	who, err := a.node.account(ctx, c.signed.Signer)
	if err != nil {
		return err
	}
	if who.sequence <= c.signed.Sequence && who.height >= c.signed.Deadline.Height {
		add(c.signed, foundDropped, true, "acknowledged, never on the chain, and past its timeout, though the account's sequence is still %d%s", who.sequence, excuse(said))
	}
	return nil
}

func stateName(s entry.State) string {
	return strings.ToLower(strings.TrimPrefix(s.String(), "STATE_"))
}

// logOf reads the published log of a gateway.
func logOf(base string) func(context.Context, entry.Queue, uint64) (entry.SignedHead, []entry.LogEntry, error) {
	return func(ctx context.Context, q entry.Queue, after uint64) (h entry.SignedHead, out []entry.LogEntry, err error) {
		r, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/v1/log/%s?after=%d", strings.TrimSuffix(base, "/"), queueNames[q], after), nil)
		if err != nil {
			return h, nil, err
		}
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			return h, nil, err
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			return h, nil, fmt.Errorf("the gateway answers %s", res.Status)
		}
		var page struct {
			Head    encoded   `json:"head"`
			Entries []encoded `json:"entries"`
		}
		if err := json.NewDecoder(io.LimitReader(res.Body, 16<<20)).Decode(&page); err != nil {
			return h, nil, err
		}
		if err := pledgeway.DecodeCanonical(page.Head.Bytes, &h); err != nil {
			return h, nil, err
		}
		for _, b := range page.Entries {
			var e entry.LogEntry
			if err := pledgeway.DecodeCanonical(b.Bytes, &e); err != nil {
				return h, nil, err
			}
			out = append(out, e)
		}
		return h, out, nil
	}
}

// errFindings makes the command fail when there is something to look at.
var errFindings = errors.New("the audit found something")

func audit(ctx context.Context, args []string) error {
	f := flag.NewFlagSet("ordergateway audit", flag.ContinueOnError)
	keys := f.String("keys", "", "the gateway's published keys, from a source you trust")
	receipts := f.String("receipts", "", `JSON file with a list of {"request": bytes, "receipts": [bytes]} in base64`)
	url := f.String("gateway", "", "address of the gateway, such as https://gateway.example")
	target := f.String("node", "", "gRPC address of a node you trust")
	nodeTLS := f.Bool("node-tls", false, "use TLS to the node")
	topic := f.String("topic", "", "topic that takes settlement commands")
	rules := entry.Rules{MaxBytes: 1 << 20}
	f.StringVar(&rules.ChainID, "chain-id", "", "the chain")
	f.StringVar(&rules.Market, "market", "", "the market")
	f.Var(list{&rules.Orders}, "orders", "intent types of the market's orders")
	f.Var(list{&rules.Quotes}, "quotes", "intent types of quotes")
	f.Var(list{&rules.Accepts}, "accepts", "intent types of acceptances")
	f.BoolVar(&rules.Certified, "certified", false, "a committee orders the regular queue")
	if err := f.Parse(args); err != nil {
		return err
	}
	a := auditor{rules: rules, topic: *topic, log: logOf(*url)}
	b, err := os.ReadFile(*keys)
	if err != nil {
		return err
	}
	if err := errors.Join(json.Unmarshal(b, &a.keys), a.keys.Validate()); err != nil {
		return fmt.Errorf("%s: %w", *keys, err)
	}
	var cases []kept
	if b, err = os.ReadFile(*receipts); err != nil {
		return err
	}
	if err := json.Unmarshal(b, &cases); err != nil {
		return fmt.Errorf("%s: %w", *receipts, err)
	}
	conn, err := dial(*target, transport(*nodeTLS))
	if err != nil {
		return err
	}
	defer conn.Close()
	a.node = newNode(conn, rules.ChainID)
	found, err := a.run(ctx, cases)
	if err != nil {
		return err
	}
	out := json.NewEncoder(os.Stdout)
	out.SetIndent("", "  ")
	if err := out.Encode(append([]finding{}, found...)); err != nil {
		return err
	}
	if len(found) > 0 {
		return errFindings
	}
	return nil
}
