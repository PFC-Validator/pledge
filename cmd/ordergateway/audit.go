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
	txtypes "github.com/cosmos/cosmos-sdk/types/tx"
	"github.com/terra-money/core/v2/cmd/marketreplica/feed"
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
	// Proof is an entry.Inclusion, when a committee gives the positions.
	Proof []byte `json:"proof,omitempty"`
}

// finding is something that an honest gateway would not have done, or that
// needs a look. Proof is only for an order that the bytes of a block show
// altered, for two signed records that conflict, and for a malformed promise.
// Whatever else a node says is a reason to look.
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
	foundSilent    = "silent"    // the gateway shows no log that fits its signed head
	foundLate      = "late"      // the promised block came first
	foundDropped   = "dropped"   // acknowledged, and not on the chain while it was good
	foundFalse     = "false"     // the chain does not have the outcome
	foundSpoiled   = "spoiled"   // the relay made the transaction fail
	foundOvertaken = "overtaken" // a later request came first, in a block or inside one
	foundSwapped   = "swapped"   // the chain has something else under the request's ID
	foundGivenUp   = "given up"  // the chain refused it for a reason that could have passed
	foundUnproven  = "unproven"  // the gateway gives a reason and shows nothing for it
	foundMalformed = "malformed" // the promise ends before it starts, or starts later than it was made
	foundFar       = "far"       // the promise is worth nothing, or not what the client asked for
	foundUnknown   = "unknown"   // the auditor's node does not have what is needed to tell
)

// auditor compares a client's receipts with the gateway's log and the chain.
type auditor struct {
	keys  entry.KeySet
	rules entry.Rules
	node  *node
	topic string
	// log reads a part of the gateway's log.
	log func(ctx context.Context, q entry.Queue, after uint64) (entry.SignedHead, []entry.LogEntry, error)
	// ask gets the receipts that the gateway has for a request. A client can
	// leave out one that speaks for the gateway, so nothing that such a receipt
	// could explain is proved without its answer.
	ask func(ctx context.Context, key string) ([]entry.SignedReceipt, error)
	// committee gives the regular queue its order, when there is one.
	committee feed.Committee

	// far is the most blocks ahead that a promise is worth something. Zero is
	// farPromise.
	far int64
	// note is told every excuse that the audit accepts, if it is set.
	note func(excuse)

	// blocks and rooms are those that this run has read.
	blocks map[int64]*block
	rooms  map[int64]room
}

// audited is one request with all that is known about it.
type audited struct {
	signed   entry.Signed
	receipts []entry.Receipt
	received *entry.Receipt
	promise  *entry.Promise
	aside    *entry.SteppedAside
	said     *entry.Outcome
	// saidMs is when it was signed.
	saidMs int64
	// unasked means that the gateway did not say whether it has more receipts.
	unasked bool
	// rank is the request's place in the order of its queue.
	rank rank
	// opened is the block in which the chain did what was asked, put the one in
	// which a settlement went on the topic, and refused the one in which the
	// chain itself first turned the request down.
	opened, put, refused int64
	// well means that this is what the client wanted. A settlement can end on
	// the topic and a cancel in a block without it.
	well bool
	// sought is the height of the state in which the auditor looked for it.
	sought int64
	// refusal is what the chain said then.
	refusal string
	// borne means that the chain bears out the reason for which the request
	// stepped aside.
	borne bool
	// lost says what the client lost with the request, when it can no longer
	// come to anything.
	lost string
}

// rank is a position in one of the orders that a queue can have: the gateway's
// own or a committee's.
type rank struct {
	order string
	at    uint64
}

const ownOrder = "gateway"

// sure reports whether records signed at these times can prove anything.
func (a auditor) sure(ms ...int64) bool { return !slices.ContainsFunc(ms, a.keys.Rotates) }

func (a auditor) run(ctx context.Context, cases []kept) (out []finding, err error) {
	add := func(q entry.Signed, kind string, proof bool, format string, args ...any) {
		out = append(out, finding{Request: q.Key(), Kind: kind, Proof: proof, Detail: fmt.Sprintf(format, args...)})
	}
	a.blocks, a.rooms, a.far = map[int64]*block{}, map[int64]room{}, cmp.Or(a.far, farPromise)
	// explained has the requests with an excuse, and whether that is the line
	// for one that was left out.
	explained, tell := map[string]bool{}, a.note
	a.note = func(e excuse) {
		explained[e.Request] = explained[e.Request] || e.Kind == excusedUnexplained
		if tell != nil {
			tell(e)
		}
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
			c.take(r.Receipt)
		}
		genuine = append(genuine, a.complete(ctx, c)...)
		if err := a.ranked(c, k.Proof); err != nil {
			add(q, foundUnknown, false, "the proof of its position: %v. To settle it: the proof that the gateway shows with the request", err)
		}
		all = append(all, c)
	}
	for i, r := range genuine {
		for _, other := range genuine[:i] {
			if entry.Contradicts(r, other) {
				out = append(out, finding{Request: r.Signer + "/" + r.RequestId, Kind: foundConflict, Proof: a.sure(r.UnixMs, other.UnixMs),
					Detail: fmt.Sprintf("two receipts for position %d of the %s queue contradict each other", r.Sequence, queueNames[r.Queue])})
			}
		}
	}
	for _, q := range queues {
		if err := a.compare(ctx, q, all, add); err != nil {
			out = append(out, finding{Kind: foundSilent, Detail: fmt.Sprintf("the log of the %s queue: %v. To settle it: the log up to a head that the gateway signed", queueNames[q], err)})
		}
	}
	for _, c := range all {
		if err := a.outcome(ctx, head, c, add); err != nil {
			return out, err
		}
		if err := a.punctual(ctx, head, c, add); err != nil {
			return out, err
		}
		if err := a.steppedAside(ctx, head, c); err != nil {
			return out, err
		}
	}
	slices.SortStableFunc(all, func(x, y *audited) int {
		return cmp.Or(cmp.Compare(x.signed.Queue, y.signed.Queue), cmp.Compare(x.rank.order, y.rank.order), cmp.Compare(x.rank.at, y.rank.at))
	})
	for i, late := range all {
		for _, first := range all[:i] {
			if err := a.overtaken(ctx, first, late, add); err != nil {
				return out, err
			}
		}
	}
	a.unfinished(head, all, out, explained)
	return out, nil
}

// unfinished lists every request that did not reach its proper end by the first
// block that was promised, whatever became of it otherwise. What the gateway
// signed about it is in the other findings and excuses, and takes nothing off
// this list. A finding without proof is listed too, unless an excuse is there.
func (a auditor) unfinished(head clock, all []*audited, found []finding, explained map[string]bool) {
	open := map[string]string{}
	for _, f := range found {
		if !f.Proof && open[f.Request] == "" {
			open[f.Request] = f.Kind + ": " + f.Detail
		}
	}
	for _, c := range all {
		key, came, p := c.signed.Key(), cmp.Or(c.put, c.opened), c.promise
		leftOut, listed := explained[key]
		e := excuse{Request: key, Kind: excusedUnknown, To: cmp.Or(came, head.height)}
		switch {
		case leftOut:
			continue
		case p == nil:
			e.Detail = "no receipt promises a block"
		case c.rank.order == "":
			e.Detail = "nothing shows its place in the queue"
		case came > p.ByHeight:
			e.Detail = fmt.Sprintf("it came in block %d, and block %d was promised", came, p.ByHeight)
		case !c.well && c.refused == 0 && (head.height < p.ByHeight || c.put > 0 && c.opened == 0):
			e.Kind, e.Detail = excusedOpen, fmt.Sprintf("the chain has not done it yet, and block %d was promised", p.ByHeight)
		case !c.well:
			e.Detail = fmt.Sprintf("the chain has not done it, and block %d was promised", p.ByHeight)
		case open[key] != "" && !listed:
			e.Detail = open[key]
		default:
			continue
		}
		if c.refused > 0 && !c.well {
			e.Detail += fmt.Sprintf(". It refused it at height %d: %s", c.refused, c.refusal)
		}
		if p != nil {
			e.From = min(p.Height, e.To)
			e.Blocks = e.To - e.From
		}
		a.note(e)
	}
}

// came is the first block in which the chain had the request in any way, or
// zero.
func (c *audited) came() (first int64) {
	for _, h := range []int64{c.opened, c.put, c.refused} {
		if h > 0 && (first == 0 || h < first) {
			first = h
		}
	}
	return first
}

func (c *audited) take(r entry.Receipt) {
	c.receipts = append(c.receipts, r)
	if r.Received != nil {
		c.received = &r
	}
	// The earliest counts, or another receipt could take a promise back.
	if p := r.Promise(); p != nil && (c.promise == nil || p.ByHeight < c.promise.ByHeight) {
		c.promise = p
	}
	if r.SteppedAside != nil {
		c.aside = r.SteppedAside
	}
	if r.Outcome != nil {
		c.said, c.saidMs = r.Outcome, r.UnixMs
	}
}

// complete adds the kinds of receipts that the client does not show. It returns
// all that the gateway has, because one can contradict what the client shows.
func (a auditor) complete(ctx context.Context, c *audited) (genuine []entry.Receipt) {
	if a.ask == nil {
		c.unasked = true
		return nil
	}
	more, err := a.ask(ctx, c.signed.Key())
	c.unasked = err != nil
	has := *c
	for _, r := range more {
		if a.keys.VerifyReceipt(r) != nil || c.signed.Matches(r.Receipt) != nil {
			continue
		}
		genuine = append(genuine, r.Receipt)
		if r.Receipt.SteppedAside != nil && has.aside == nil || r.Receipt.Outcome != nil && has.said == nil ||
			r.Receipt.Received != nil && has.received == nil || r.Receipt.Queued != nil && has.promise == nil {
			c.take(r.Receipt)
		}
	}
	return genuine
}

// ranked finds the order that the request has a place in. Every receipt has the
// gateway's own, and a gateway hands requests to a broker in that order.
func (a auditor) ranked(c *audited, proof []byte) error {
	if len(c.receipts) > 0 {
		c.rank = rank{ownOrder, c.receipts[0].Sequence}
	}
	if !a.rules.Certified || c.signed.Queue != entry.Queue_QUEUE_REGULAR {
		return nil
	}
	c.rank = rank{}
	if len(proof) == 0 || a.committee == nil {
		return nil
	}
	var p entry.Inclusion
	if err := pledgeway.DecodeCanonical(proof, &p); err != nil {
		return err
	}
	raw, err := c.signed.Request.Marshal()
	if err != nil {
		return err
	}
	sequenced, err := entry.ToSequence(raw, c.signed)
	if err != nil {
		return err
	}
	if err := p.Verify(a.committee, a.rules.ChainID, a.rules.Market, sequenced); err != nil {
		return err
	}
	c.rank = rank{"committee", p.Position}
	return nil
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
		return err
	}
	var after uint64
	var last []byte
	changed := map[*audited]entry.LogEntry{}
	for len(entries) > 0 && after < first.Head.Sequence {
		if e := entries[0]; e.Gateway != a.keys.Gateway || e.ChainId != a.rules.ChainID || e.Market != a.rules.Market || e.Queue != q {
			return errors.New("it is another log")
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
					changed[c] = e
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
		return errors.New("it does not lead to its signed head")
	}
	// Only a log that leads to the signed head is the gateway's word.
	for _, c := range all {
		if e, ok := changed[c]; ok {
			add(c.signed, foundRewritten, a.sure(c.received.UnixMs, first.Head.UnixMs), "position %d of the %s queue now has digest %x", e.Sequence, queueNames[q], e.Digest)
		}
	}
	for at, missing := range want {
		for _, c := range missing {
			// A head from before the receipt can come out of somebody's cache.
			if first.Head.UnixMs < c.received.UnixMs {
				add(c.signed, foundUnknown, false, "the head of the %s queue is older than the receipt. To settle it: a head from %s or later", queueNames[q], time.UnixMilli(c.received.UnixMs).UTC().Format(time.RFC3339))
				continue
			}
			// Its head can have been read while the receipt was on its way to disk.
			add(c.signed, foundRewritten, false, "the signed head of the %s queue is %d and the receipt is for position %d. To settle it: a log that goes further", queueNames[q], first.Head.Sequence, at)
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
	said := c.said
	if said == nil {
		return a.dropped(ctx, head, c, false, add)
	}
	switch said.State {
	case ends[c.signed.Kind], entry.State_STATE_REFUSED, entry.State_STATE_EXPIRED:
	default:
		add(c.signed, foundFalse, false, "a %s cannot end as %s", c.signed.Kind, stateName(said.State))
		c.said = nil
		return a.dropped(ctx, head, c, false, add)
	}
	excused := false
	if said.TxHash != "" {
		tx, err := a.named(ctx, c, said.TxHash, said.Height, add)
		if err != nil {
			return err
		}
		if tx == nil {
			return a.dropped(ctx, head, c, false, add)
		}
		if excused, err = a.transaction(ctx, c, *tx, add); err != nil {
			return err
		}
	}
	if said.RefusedTxHash != "" {
		tx, err := a.named(ctx, c, said.RefusedTxHash, 0, add)
		if err != nil {
			return err
		}
		switch {
		case tx == nil:
		case tx.code == 0:
			add(c.signed, foundFalse, false, "transaction %s did not fail", said.RefusedTxHash)
		case relayAtFault(c.signed, *tx):
			add(c.signed, foundSpoiled, false, "transaction %s failed because of the relay: %s", said.RefusedTxHash, *tx)
		case !tx.clock().passed(c.signed.Deadline):
			c.refused, c.refusal = tx.height, tx.log
			if said.State != entry.State_STATE_EXPIRED {
				break
			}
			excused = true
			add(c.signed, foundGivenUp, false, "the chain refused it at height %d, and did not take it before the deadline: %s", tx.height, *tx)
		}
	}
	early := c.signed.Deadline.UnixTime == 0 && said.Height < c.signed.Deadline.Height
	if said.State == entry.State_STATE_EXPIRED && said.Height <= head.height && (early || !head.passed(c.signed.Deadline)) {
		add(c.signed, foundFalse, false, "the gateway says that it expired at height %d, before its deadline", said.Height)
	}
	return a.dropped(ctx, head, c, excused, add)
}

// named returns the transaction that a gateway names, when it is on the chain
// and has the request. Only the bytes of the block prove that it has something
// else, because the index is the node's word.
func (a auditor) named(ctx context.Context, c *audited, hash string, height int64, add adder) (tx *result, err error) {
	q := c.signed
	tx, err = a.node.find(ctx, hash)
	if err != nil {
		return nil, err
	}
	if height == 0 && tx != nil {
		height = tx.height
	}
	// A settlement's height is that of the topic's result, which can be another
	// transaction's.
	if height > 0 && !command(q) {
		if b, err := a.block(ctx, height); err == nil {
			raw := b.raw(hash)
			if raw == nil {
				add(q, foundFalse, false, "block %d does not have transaction %s", height, hash)
				return nil, nil
			}
			if m := contents(raw).messages; len(m) > 0 && !slices.Contains(m, nil) && !a.carries(result{messages: m}, hash, q) {
				add(q, foundFalse, a.sure(c.saidMs) && !resigned(q, raw), "transaction %s does not have what was signed", hash)
				return nil, nil
			}
		}
	}
	if tx == nil {
		add(q, foundUnknown, false, "the node's index has no transaction %s. To settle it: a node with the block at height %d and a complete index", hash, height)
		return nil, nil
	}
	if slices.Contains(tx.messages, nil) {
		add(q, foundUnknown, false, "transaction %s has a message that this program does not know. To settle it: a program that knows it", hash)
		return nil, nil
	}
	if !a.carries(*tx, hash, q) {
		add(q, foundFalse, false, "transaction %s does not have what was signed", hash)
		return nil, nil
	}
	return tx, nil
}

// transaction checks what a gateway says of the transaction with the request.
// excused means that the chain itself turned the request down for good.
func (a auditor) transaction(ctx context.Context, c *audited, tx result, add adder) (excused bool, err error) {
	q, said := c.signed, c.said
	refused := said.State == entry.State_STATE_REFUSED
	// A command's outcome is in the topic and not in the transaction.
	if command(q) && (tx.code == 0 || !refused) {
		return false, nil
	}
	if tx.height != said.Height || (tx.code != 0) != refused || tx.codespace != said.Codespace || tx.code != said.Code {
		add(q, foundFalse, false, "transaction %s ended with %s at height %d, and the gateway says %s with %s/%d at height %d",
			said.TxHash, tx, tx.height, stateName(said.State), said.Codespace, said.Code, said.Height)
	}
	switch {
	case tx.code == 0:
		return false, nil
	// The principal made the whole transaction of a cancel.
	case q.Kind == entry.KindCancel:
		return true, nil
	case relayAtFault(q, tx):
		// Either way nothing in it refuses the request for good.
		add(q, foundSpoiled, false, "transaction %s failed because of the relay: %s", said.TxHash, tx)
		return false, nil
	case tx.clock().passed(q.Deadline):
		// It was sent when the chain could not take it any more.
		return false, nil
	}
	c.refused, c.refusal = tx.height, tx.log
	if refused && !tx.final(q) {
		add(q, foundGivenUp, false, "the gateway gave it up at height %d for a reason that could have passed: %s", tx.height, tx)
	}
	if q.Kind == entry.KindSettle && tx.is(pledgeway.ErrExpired) {
		c.lost, err = a.ranOut(ctx, c)
	}
	return true, err
}

// ranOut says which part of a trade was good when the gateway took its
// settlement, and ran out before it was sent.
func (a auditor) ranOut(ctx context.Context, c *audited) (string, error) {
	if c.promise == nil {
		return "", nil
	}
	taken, err := a.block(ctx, c.promise.Height)
	if err != nil {
		return "", nil
	}
	t := c.signed.Request.Settle.Terms
	for name, id := range map[string]string{"quote": t.QuoteId, "acceptance": t.AcceptId} {
		res, err := a.node.intents.Intent(ctx, &intents.QueryIntentRequest{Id: id})
		if missing(err) {
			continue
		}
		if err != nil {
			return "", err
		}
		if d := res.Intent.Doc.Deadline; !taken.passed(d) {
			return fmt.Sprintf("the %s was good at height %d, when the gateway took the settlement, and had run out when it was sent", name, taken.height), nil
		}
	}
	return "", nil
}

// dropped looks for the request on the chain itself.
func (a auditor) dropped(ctx context.Context, head clock, c *audited, excused bool, add adder) error {
	if c.signed.Kind == entry.KindCancel {
		return a.cancelled(ctx, c, excused, add)
	}
	said := c.said
	var seen int64
	var err error
	switch {
	case command(c.signed):
		var there bool
		if there, seen, err = a.settlement(ctx, head, c, add); there {
			c.sought = head.height
			return err
		}
	case c.signed.Kind == entry.KindSettle:
		c.opened, seen, err = a.node.trade(ctx, c.signed.Request.Settle.Terms.QuoteId, c.signed.Request.Settle.Terms.AcceptId)
	default:
		c.opened, seen, err = a.node.opened(ctx, c.signed.DigestHex())
	}
	c.sought, c.well = seen, c.opened > 0
	switch {
	case err != nil:
		return err
	case c.opened > 0:
		if said != nil && said.State != ends[c.signed.Kind] {
			// Somebody else can have brought it later.
			add(c.signed, foundFalse, false, "the gateway says %s at height %d and the chain has it since height %d", stateName(said.State), said.Height, c.opened)
		} else if said != nil && said.TxHash == "" && said.Height != c.opened {
			add(c.signed, foundFalse, false, "the gateway says height %d and the chain has it since height %d", said.Height, c.opened)
		}
		return nil
	case seen < head.height:
		add(c.signed, foundUnknown, false, "the node's state is at height %d and its last block at %d. To settle it: a node whose state is at height %d", seen, head.height, head.height)
		return nil
	case said != nil && seen < said.Height:
		add(c.signed, foundUnknown, false, "%s", ahead(said, seen))
		return nil
	case said != nil && said.State == ends[c.signed.Kind]:
		if has, err := a.node.has(ctx, a.topic, c.signed, said.Height); err != nil {
			add(c.signed, foundUnknown, false, "the gateway says %s at height %d, and the chain does not have it now: %v. To settle it: a node with the state of height %d", stateName(said.State), said.Height, err, said.Height)
		} else if !has {
			add(c.signed, foundFalse, false, "the gateway says %s and the chain did not have it at height %d", stateName(said.State), said.Height)
		}
	}
	switch {
	case excused || c.received == nil:
	case head.passed(c.signed.Deadline):
		c.lost = fmt.Sprintf("acknowledged at %s and never on the chain, which is past the deadline (height %d, unix time %d)",
			time.UnixMilli(c.received.UnixMs).UTC().Format(time.RFC3339), c.signed.Deadline.Height, c.signed.Deadline.UnixTime)
	case said != nil && said.State == entry.State_STATE_REFUSED && said.TxHash == "":
		add(c.signed, foundUnproven, false, "no transaction shows a refusal%s", reason(said))
	}
	return nil
}

// ahead says that the auditor's node cannot judge an outcome yet.
func ahead(said *entry.Outcome, height int64) string {
	return fmt.Sprintf("the gateway says %s at height %d, and the node is at %d. To settle it: a node that is at least there", stateName(said.State), said.Height, height)
}

// reason is what a gateway gives for sending nothing. An honest one can have
// such a reason, so a reader has to see it.
func reason(said *entry.Outcome) string {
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
			if command(q) && carriesCommand(a.topic, *m, q) {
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

// resigned reports whether a transaction is the client's cancel with another
// signature. Only the client can make one, so it says nothing of the gateway.
func resigned(q entry.Signed, raw []byte) bool {
	var is, was txtypes.TxRaw
	return q.Kind == entry.KindCancel && is.Unmarshal(raw) == nil && was.Unmarshal(q.Request.Cancel.Tx) == nil &&
		bytes.Equal(is.BodyBytes, was.BodyBytes) && bytes.Equal(is.AuthInfoBytes, was.AuthInfoBytes)
}

// same reports whether a message has the client's intent under the same
// mandate, and a signature for it that the chain takes. The signature's own
// bytes can differ, because a client can sign twice.
func (a auditor) same(q entry.Signed, p entry.Place) bool {
	if q.Kind != entry.KindPlace {
		return false
	}
	raw, err := (&entry.Request{Place: &p}).Marshal()
	if err != nil {
		return false
	}
	got, err := a.rules.Check(raw)
	return err == nil && got.Signer == q.Signer && bytes.Equal(got.SignedDigest, q.SignedDigest)
}

// relayAtFault reports a failure that says nothing about the request: the
// transaction had too little gas or no right to run, or something else in it.
func relayAtFault(q entry.Signed, r result) bool {
	if command(q) {
		return admission.MessageOf(r.log) < 0 || len(r.messages) > 2 || r.is(pledgeway.ErrUnauthorized)
	}
	return admission.MessageOf(r.log) < 0 || len(r.messages) != 1
}

// shownAtFault is the part of relayAtFault that the transaction and its code
// show. A node's words for a failure are not in the block's results.
func shownAtFault(q entry.Signed, r result) bool {
	most := 1
	if command(q) {
		most = 2
	}
	return len(r.messages) > most || r.is(sdkerrors.ErrOutOfGas, sdkerrors.ErrInsufficientFee, sdkerrors.ErrWrongSequence, sdkerrors.ErrTxTimeoutHeight)
}

type adder = func(entry.Signed, string, bool, string, ...any)

// settlement compares a batch settlement with its command on the topic.
func (a auditor) settlement(ctx context.Context, head clock, c *audited, add adder) (there bool, seen int64, err error) {
	got, seen, err := a.node.command(ctx, a.topic, c.signed.DigestHex())
	if err != nil || got == nil {
		return false, seen, err
	}
	if !carriesCommand(a.topic, enqueuedAs(*got), c.signed) {
		// Every publisher of the topic could do this.
		add(c.signed, foundSwapped, false, "%s put another command on the topic under the settlement's ID", got.Publisher)
		return true, 0, nil
	}
	// Without its entry the blocks still show when it came.
	if c.put, err = a.node.entered(ctx, a.topic, got.Sequence); err != nil {
		return true, 0, err
	}
	o, closed := commandOutcome(*got)
	if closed {
		c.opened, c.well = o.Height, o.State == entry.State_STATE_SETTLED
	}
	switch said := c.said; {
	case said != nil && !closed && said.Height > head.height:
		add(c.signed, foundUnknown, false, "%s", ahead(said, head.height))
	case said != nil && (!closed || o.State != said.State || o.Height != said.Height):
		add(c.signed, foundFalse, false, "the gateway says %s at height %d and the topic has the command as %s at height %d", stateName(said.State), said.Height, got.State, got.ResolvedHeight)
	}
	return true, 0, nil
}

// cancelled looks at a cancel. The client's own later transactions can make
// one useless, so a gateway is at fault only when the account did not move.
func (a auditor) cancelled(ctx context.Context, c *audited, excused bool, add adder) error {
	said := c.said
	tx, err := a.node.find(ctx, hashOf(c.signed.Request.Cancel.Tx))
	if err != nil {
		return err
	}
	if tx != nil {
		c.opened, c.well = tx.height, tx.code == 0
		if tx.code != 0 {
			c.refused, c.refusal = tx.height, tx.log
		}
		if said != nil && said.TxHash == "" {
			// Its node's index can have been behind when it said so.
			add(c.signed, foundFalse, false, "the gateway says %s and the chain has the transaction at height %d", stateName(said.State), tx.height)
		}
		return nil
	}
	if c.received == nil || excused {
		return nil
	}
	who, err := a.node.account(ctx, c.signed.Signer)
	if err != nil {
		return err
	}
	switch {
	case said != nil && who.height < said.Height:
		add(c.signed, foundUnknown, false, "%s", ahead(said, who.height))
	// An index that is behind does not have a transaction that used the
	// sequence. The sequence itself is state.
	case who.sequence > c.signed.Sequence:
		add(c.signed, foundUnproven, false, "the node's index does not have it, and a transaction used sequence %d. Only the signer can say whether it was meant to%s", c.signed.Sequence, reason(said))
	case said != nil && said.State != entry.State_STATE_EXPIRED:
		add(c.signed, foundFalse, false, "the gateway says %s and the account's sequence is still %d", stateName(said.State), who.sequence)
	case who.height >= c.signed.Deadline.Height:
		c.lost = fmt.Sprintf("acknowledged, never on the chain, and past its timeout, though the account's sequence is still %d", who.sequence)
	}
	return nil
}

func stateName(s entry.State) string {
	return strings.ToLower(strings.TrimPrefix(s.String(), "STATE_"))
}

// logOf reads the published log of a gateway.
func logOf(base string) func(context.Context, entry.Queue, uint64) (entry.SignedHead, []entry.LogEntry, error) {
	return func(ctx context.Context, q entry.Queue, after uint64) (h entry.SignedHead, out []entry.LogEntry, err error) {
		var page struct {
			Head    encoded   `json:"head"`
			Entries []encoded `json:"entries"`
		}
		if err := read(ctx, fmt.Sprintf("%s/v1/log/%s?after=%d", base, queueNames[q], after), &page); err != nil {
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

// receiptsOf asks a gateway for the receipts of a request.
func receiptsOf(base string) func(context.Context, string) ([]entry.SignedReceipt, error) {
	return func(ctx context.Context, key string) (out []entry.SignedReceipt, err error) {
		var a struct {
			Receipts []encoded `json:"receipts"`
		}
		if err := read(ctx, base+"/v1/requests/"+key, &a); err != nil {
			return nil, err
		}
		for _, b := range a.Receipts {
			var r entry.SignedReceipt
			if err := pledgeway.DecodeCanonical(b.Bytes, &r); err != nil {
				return nil, err
			}
			out = append(out, r)
		}
		return out, nil
	}
}

func read(ctx context.Context, address string, to any) error {
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return err
	}
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("the gateway answers %s", res.Status)
	}
	return json.NewDecoder(io.LimitReader(res.Body, 16<<20)).Decode(to)
}

// errFindings makes the command fail when there is something to look at.
var errFindings = errors.New("the audit found something")

func audit(ctx context.Context, args []string, to io.Writer) error {
	f := flag.NewFlagSet("ordergateway audit", flag.ContinueOnError)
	keys := f.String("keys", "", "the gateway's published keys, from a source you trust")
	receipts := f.String("receipts", "", `JSON file with a list of {"request": bytes, "receipts": [bytes], "proof": bytes} in base64`)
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
	committee := f.String("committee", "", "JSON file of the sequencing committee, when it orders the regular queue")
	far := f.Int64("max-promise", farPromise, "most blocks ahead that a promise is worth something to you")
	if err := f.Parse(args); err != nil {
		return err
	}
	base := strings.TrimSuffix(*url, "/")
	rules.Certified = *committee != ""
	a := auditor{rules: rules, topic: *topic, log: logOf(base), ask: receiptsOf(base), far: *far}
	if rules.Certified {
		var err error
		if a.committee, err = loadCommittee(*committee); err != nil {
			return err
		}
	}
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
	// The findings hold for the chain as the node knows it, so they come with
	// the block that it had.
	last, hash, err := a.node.last(ctx)
	if err != nil {
		return err
	}
	excuses := []excuse{}
	a.note = func(e excuse) { excuses = append(excuses, e) }
	found, err := a.run(ctx, cases)
	if err != nil {
		return err
	}
	out := json.NewEncoder(to)
	out.SetIndent("", "  ")
	if err := out.Encode(map[string]any{
		"node":     map[string]any{"height": last.height, "hash": hash, "time": time.Unix(last.unix, 0).UTC()},
		"findings": append([]finding{}, found...),
		"excuses":  excuses,
		"totals":   sum(a.keys.Gateway, len(cases), found, excuses),
	}); err != nil {
		return err
	}
	if len(found) > 0 {
		return errFindings
	}
	return nil
}
