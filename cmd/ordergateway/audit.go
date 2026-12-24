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

	"github.com/terra-money/core/v2/cmd/ordergateway/admission"
	"github.com/terra-money/core/v2/cmd/ordergateway/entry"
	agents "github.com/terra-money/core/v2/x/agents/types"
	intents "github.com/terra-money/core/v2/x/intents/types"
	market "github.com/terra-money/core/v2/x/marketexecution/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	topics "github.com/terra-money/core/v2/x/topics/types"
)

// kept is what a client keeps of a request: the bytes it sent and the receipts
// it got. The bytes are those of an entry.Request and of entry.SignedReceipt.
type kept struct {
	Request  []byte   `json:"request"`
	Receipts [][]byte `json:"receipts"`
}

// finding is something that an honest gateway would not have done, or that
// needs a look. Proof means that signed statements and what the chain has
// committed show it to anyone.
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
	foundSwapped   = "swapped"   // the chain has something else under the request's ID
	foundGivenUp   = "given up"  // the chain refused it for a reason that could have passed
	foundUnproven  = "unproven"  // the gateway gives a reason and shows nothing for it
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
	// refused means that a genuine transaction shows why it came late.
	refused bool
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
			if !first.refused && first.received != nil && late.received != nil && first.received.Queue == late.received.Queue && late.opened > 0 && first.opened > late.opened {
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

// ends are the states in which each kind of request can end well.
var ends = map[string]entry.State{
	entry.KindPlace: entry.State_STATE_ACCEPTED, entry.KindSettle: entry.State_STATE_SETTLED, entry.KindCancel: entry.State_STATE_CANCELLED,
}

// outcome compares what the gateway said with what the chain has. The whole
// request has to be in the transaction that the gateway names, and the chain's
// own state has the last word.
func (a auditor) outcome(ctx context.Context, head clock, c *audited, add adder) error {
	var said *entry.Outcome
	for _, r := range c.receipts {
		if r.Outcome != nil {
			said = r.Outcome
		}
	}
	excused := false
	if said != nil {
		switch said.State {
		case ends[c.signed.Kind], entry.State_STATE_REFUSED, entry.State_STATE_EXPIRED:
		default:
			add(c.signed, foundFalse, true, "a %s cannot end as %s", c.signed.Kind, stateName(said.State))
			return nil
		}
		if said.TxHash != "" {
			tx, err := a.named(ctx, c.signed, said.TxHash, add)
			if err != nil || tx == nil {
				return errors.Join(err, a.dropped(ctx, head, c, said, false, add))
			}
			if excused, err = a.transaction(c.signed, said, *tx, add); err != nil {
				return err
			}
		}
		if said.RefusedTxHash != "" {
			tx, err := a.named(ctx, c.signed, said.RefusedTxHash, add)
			if err != nil {
				return err
			}
			switch {
			case tx == nil:
			case tx.code == 0:
				add(c.signed, foundFalse, true, "transaction %s did not fail", said.RefusedTxHash)
			case relayAtFault(c.signed, *tx):
				add(c.signed, foundSpoiled, true, "transaction %s failed because of the relay: %s", said.RefusedTxHash, *tx)
			case !tx.clock().passed(c.signed.Deadline):
				c.refused = true
				if said.State != entry.State_STATE_EXPIRED {
					break
				}
				excused = true
				add(c.signed, foundGivenUp, false, "the chain refused it at height %d, and did not take it before the deadline: %s", tx.height, *tx)
			}
		}
		if d := c.signed.Deadline; said.State == entry.State_STATE_EXPIRED && (!head.passed(d) || d.UnixTime == 0 && said.Height < d.Height) {
			add(c.signed, foundFalse, true, "the gateway says that it expired at height %d, before its deadline", said.Height)
		}
	}
	return a.dropped(ctx, head, c, said, excused, add)
}

// named returns the transaction that a gateway names, when it is on the chain
// and has the request.
func (a auditor) named(ctx context.Context, q entry.Signed, hash string, add adder) (*result, error) {
	tx, err := a.node.find(ctx, hash)
	if err != nil {
		return nil, err
	}
	if tx == nil {
		add(q, foundFalse, false, "the chain has no transaction %s", hash)
		return nil, nil
	}
	if !a.carries(*tx, hash, q) {
		add(q, foundFalse, true, "transaction %s does not have what was signed", hash)
		return nil, nil
	}
	return tx, nil
}

// transaction checks what a gateway says of the transaction with the request.
// excused means that the chain itself turned the request down for good.
func (a auditor) transaction(q entry.Signed, said *entry.Outcome, tx result, add adder) (excused bool, err error) {
	refused := said.State == entry.State_STATE_REFUSED
	// A command's outcome is in the topic and not in the transaction.
	if command(q) && (tx.code == 0 || !refused) {
		return false, nil
	}
	if tx.height != said.Height || (tx.code != 0) != refused || tx.codespace != said.Codespace || tx.code != said.Code {
		add(q, foundFalse, true, "transaction %s ended with %s at height %d, and the gateway says %s with %s/%d at height %d",
			said.TxHash, tx, tx.height, stateName(said.State), said.Codespace, said.Code, said.Height)
	}
	switch {
	case tx.code == 0:
		return false, nil
	// The principal made the whole transaction of a cancel.
	case q.Kind == entry.KindCancel:
		return true, nil
	case relayAtFault(q, tx):
		add(q, foundSpoiled, true, "transaction %s failed because of the relay: %s", said.TxHash, tx)
		return false, nil
	case tx.clock().passed(q.Deadline):
		// It was sent when the chain could not take it any more.
		return false, nil
	case refused && !tx.final(q):
		add(q, foundGivenUp, true, "the gateway gave it up at height %d for a reason that could have passed: %s", tx.height, tx)
	}
	return true, nil
}

// dropped looks for the request on the chain itself.
func (a auditor) dropped(ctx context.Context, head clock, c *audited, said *entry.Outcome, excused bool, add adder) error {
	if c.signed.Kind == entry.KindCancel {
		return a.cancelled(ctx, c, said, excused, add)
	}
	var taken int64
	var err error
	switch {
	case command(c.signed):
		var there bool
		if there, err = a.settlement(ctx, c, said, add); there {
			return err
		}
	case c.signed.Kind == entry.KindSettle:
		taken, _, err = a.node.trade(ctx, c.signed.Request.Settle.Terms.QuoteId, c.signed.Request.Settle.Terms.AcceptId)
	default:
		taken, _, err = a.node.opened(ctx, c.signed.DigestHex())
		c.opened = taken
	}
	if err != nil {
		return err
	}
	switch {
	case taken > 0:
		if said != nil && said.State != ends[c.signed.Kind] {
			add(c.signed, foundFalse, true, "the gateway says %s and the chain has it since height %d", stateName(said.State), taken)
		} else if said != nil && said.TxHash == "" && said.Height != taken {
			add(c.signed, foundFalse, true, "the gateway says height %d and the chain has it since height %d", said.Height, taken)
		}
		return nil
	case said != nil && said.State == ends[c.signed.Kind]:
		add(c.signed, foundFalse, true, "the gateway says %s and the chain does not have it", stateName(said.State))
	}
	switch {
	case excused || c.received == nil:
	case head.passed(c.signed.Deadline):
		add(c.signed, foundDropped, true, "acknowledged at %s and never on the chain, which is past the deadline (height %d, unix time %d)%s",
			time.UnixMilli(c.received.UnixMs).UTC().Format(time.RFC3339), c.signed.Deadline.Height, c.signed.Deadline.UnixTime, excuse(said))
	case said != nil && said.State == entry.State_STATE_REFUSED && said.TxHash == "":
		add(c.signed, foundUnproven, false, "no transaction shows a refusal%s", excuse(said))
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

// carries reports whether a transaction has a request in it, with everything
// that was signed.
func (a auditor) carries(tx result, hash string, q entry.Signed) bool {
	if q.Kind == entry.KindCancel {
		return strings.EqualFold(hash, hashOf(q.Request.Cancel.Tx))
	}
	for _, m := range tx.messages {
		switch m := m.(type) {
		case *intents.MsgSubmitIntent:
			if a.same(q, entry.Place{Doc: m.Doc, PublicKey: m.PublicKey, Signature: m.Signature}) {
				return true
			}
		case *agents.MsgSubmitDelegated:
			if a.same(q, entry.Place{Doc: m.Doc, PublicKey: m.PublicKey, Signature: m.Signature, MandateId: m.MandateId}) {
				return true
			}
		case *market.MsgSettleQuote:
			if q.Kind == entry.KindSettle && !command(q) && m.QuoteId == q.Request.Settle.Terms.QuoteId && m.AcceptId == q.Request.Settle.Terms.AcceptId {
				return true
			}
		case *topics.MsgEnqueue:
			if command(q) && a.enqueues(*m, q) {
				return true
			}
		case *topics.MsgExecute:
			// The topic has what is executed, and settlement compares it.
			if command(q) && len(tx.messages) == 1 && m.Topic == a.topic && m.CommandId == q.DigestHex() {
				return true
			}
		}
	}
	return false
}

// same reports whether a message has the client's intent under the same
// mandate, and a signature for it that the chain takes. The signature's own
// bytes can differ, because a client can sign twice.
func (a auditor) same(q entry.Signed, p entry.Place) bool {
	if q.Kind != entry.KindPlace || p.MandateId != q.Request.Place.MandateId {
		return false
	}
	raw, err := (&entry.Request{Place: &p}).Marshal()
	if err != nil {
		return false
	}
	got, err := a.rules.Check(raw)
	return err == nil && got.Signer == q.Signer && bytes.Equal(got.Digest, q.Digest)
}

// enqueues reports whether a command is the settlement that was signed.
func (a auditor) enqueues(m topics.MsgEnqueue, q entry.Signed) bool {
	want, err := enqueued(a.topic, m.Publisher, q)
	if err != nil {
		return false
	}
	return m.Topic == want.Topic && m.CommandId == want.CommandId && m.Handler == want.Handler && m.HandlerVersion == want.HandlerVersion &&
		bytes.Equal(m.Body, want.Body) && m.Deadline == want.Deadline
}

// relayAtFault reports a failure that says nothing about the request: the
// transaction had too little gas or no right to run, or something else in it.
func relayAtFault(q entry.Signed, r result) bool {
	if command(q) {
		return admission.MessageOf(r.log) < 0 || len(r.messages) > 2 || r.is(pledgeway.ErrUnauthorized)
	}
	return admission.MessageOf(r.log) < 0 || len(r.messages) != 1
}

type adder = func(entry.Signed, string, bool, string, ...any)

// settlement compares a batch settlement with its command on the topic.
func (a auditor) settlement(ctx context.Context, c *audited, said *entry.Outcome, add adder) (there bool, err error) {
	got, _, err := a.node.command(ctx, a.topic, c.signed.DigestHex())
	if err != nil || got == nil {
		return false, err
	}
	if !a.enqueues(topics.MsgEnqueue{
		Publisher: got.Publisher, Topic: got.Topic, CommandId: got.CommandId, Handler: got.Handler, HandlerVersion: got.HandlerVersion, Body: got.Body, Deadline: got.Deadline,
	}, c.signed) {
		add(c.signed, foundSwapped, true, "%s put another command on the topic under the settlement's ID", got.Publisher)
		return true, nil
	}
	if said == nil {
		return true, nil
	}
	if o, closed := commandOutcome(*got); !closed || o.State != said.State || o.Height != said.Height {
		add(c.signed, foundFalse, true, "the gateway says %s at height %d and the topic has the command as %s at height %d", stateName(said.State), said.Height, got.State, got.ResolvedHeight)
	}
	return true, nil
}

// cancelled looks at a cancel. The client's own later transactions can make
// one useless, so a gateway is at fault only when the account did not move.
func (a auditor) cancelled(ctx context.Context, c *audited, said *entry.Outcome, excused bool, add adder) error {
	tx, err := a.node.find(ctx, hashOf(c.signed.Request.Cancel.Tx))
	if err != nil {
		return err
	}
	if tx != nil {
		if said != nil && said.TxHash == "" {
			add(c.signed, foundFalse, true, "the gateway says %s and the chain has the transaction at height %d", stateName(said.State), tx.height)
		}
		return nil
	}
	if said != nil && said.State == entry.State_STATE_CANCELLED {
		add(c.signed, foundFalse, false, "the gateway says cancelled and the chain does not have the transaction")
	}
	if c.received == nil || excused {
		return nil
	}
	who, err := a.node.account(ctx, c.signed.Signer)
	if err != nil {
		return err
	}
	switch {
	case who.sequence > c.signed.Sequence:
		add(c.signed, foundUnproven, false, "never on the chain, where another transaction used sequence %d. Only the signer can say whether it was meant to%s", c.signed.Sequence, excuse(said))
	case who.height >= c.signed.Deadline.Height:
		add(c.signed, foundDropped, true, "acknowledged, never on the chain, and past its timeout, though the account's sequence is still %d%s", who.sequence, excuse(said))
	case said != nil && said.State == entry.State_STATE_REFUSED:
		add(c.signed, foundFalse, true, "the gateway says refused and the account's sequence is still %d", who.sequence)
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
