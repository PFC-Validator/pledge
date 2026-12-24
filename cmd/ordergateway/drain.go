package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/cmd/ordergateway/entry"
	agents "github.com/terra-money/core/v2/x/agents/types"
	intents "github.com/terra-money/core/v2/x/intents/types"
	market "github.com/terra-money/core/v2/x/marketexecution/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	topics "github.com/terra-money/core/v2/x/topics/types"
)

// item is a request at its position in a source.
type item struct {
	position uint64
	body     []byte
}

// source gives the requests of a queue in their final order: a gateway's own
// log, a broker partition, or what a committee certified.
type source interface {
	next(ctx context.Context, after uint64, limit int) ([]item, error)
}

// localLog orders requests as this gateway received them.
type localLog struct {
	store *store
	queue entry.Queue
}

func (l localLog) next(_ context.Context, after uint64, limit int) ([]item, error) {
	records, err := l.store.records(l.queue, after, limit)
	out := make([]item, len(records))
	for i, r := range records {
		out[i] = item{r.Entry.Sequence, r.Request}
	}
	return out, err
}

// budget is how many transactions a gateway sends for each block. Part of it
// is kept for cancels, so that no backlog can use it up.
type budget struct {
	total, cancels int

	mu            sync.Mutex
	height        int64
	sent, regular int
}

func (b *budget) take(height int64, cancel bool) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if height > b.height {
		b.height, b.sent, b.regular = height, 0, 0
	}
	if b.sent >= b.total || !cancel && b.regular >= b.total-b.cancels {
		return false
	}
	b.sent++
	if !cancel {
		b.regular++
	}
	return true
}

// pace is how the relay sends.
type pace struct {
	// batch is the most orders in one transaction.
	batch int
	// baseGas and orderGas make up a transaction's gas limit, up to maxGas.
	baseGas, orderGas, maxGas uint64
	gasPrice                  sdk.DecCoin
	// timeout is after how many blocks an unsent transaction is dead.
	timeout int64
	// resend is how often a transaction that is not committed is offered
	// again, and index how long to wait for a node's transaction index.
	resend, index time.Duration
	// window is how many cancels can be under way at once.
	window int
	// retry is the first pause before a settlement is tried again. It
	// doubles up to maxRetry.
	retry, maxRetry time.Duration
}

// drain takes one queue to the chain. Its only state that matters is in the
// store: the position, the flight and the outcomes.
type drain struct {
	queue  entry.Queue
	source source
	read   func([]byte) (entry.Signed, error)
	store  *store
	node   *node
	key    *secp256k1.PrivKey
	budget *budget
	pace   pace
	// topic takes the settlements.
	topic string
	now   func() time.Time

	size    int
	gas     uint64
	offered time.Time
	missed  time.Time
	pause   time.Duration
	until   time.Time

	// sent and waiting are about the cancels of the current round's window. A
	// restart forgets them, which only repeats a wait or a harmless send.
	sent, waiting map[string]time.Time

	mu sync.Mutex
	// notes has what the node last said about a request that is still open.
	notes map[string]string
}

func (d *drain) note(q entry.Signed, text string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if text == "" {
		delete(d.notes, q.Key())
		return
	}
	d.notes[q.Key()] = text
}

func (d *drain) noteOf(key string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.notes[key]
}

// run drains until the context ends. A failure to reach the node changes
// nothing, and the next round looks again.
func (d *drain) run(ctx context.Context, poll time.Duration) {
	step := d.step
	if d.queue == entry.Queue_QUEUE_CANCEL {
		step = d.cancels
	}
	loop(ctx, queueNames[d.queue]+" queue", poll, step)
}

// slower backs off when the chain does not take what is sent.
func (d *drain) slower() {
	d.size = max(1, d.size/2)
	d.pause = min(max(d.pause*2, d.pace.retry), d.pace.maxRetry)
	d.until = d.now().Add(d.pause)
}

func (d *drain) faster() {
	d.size, d.pause, d.until = min(d.pace.batch, max(1, d.size*2)), 0, time.Time{}
}

// step does the next thing for the regular or the trade queue. There is never
// more than one transaction under way, so the chain cannot see a later request
// before an earlier one.
func (d *drain) step(ctx context.Context) (progress bool, err error) {
	if d.size == 0 {
		d.size = d.pace.batch
	}
	f, err := d.store.flight(d.queue)
	if err != nil {
		return false, err
	}
	if f != nil {
		return d.land(ctx, f)
	}
	if paused, err := d.store.mark(d.queue, markPaused); err != nil || paused != 0 || d.now().Before(d.until) {
		return false, err
	}
	position, err := d.store.mark(d.queue, markPosition)
	if err != nil {
		return false, err
	}
	head, err := d.node.head(ctx)
	if err != nil {
		return false, err
	}
	items, err := d.source.next(ctx, position, d.pace.batch)
	if err != nil || len(items) == 0 {
		return false, err
	}
	var done []resolved
	var send []entry.Signed
	first, last := uint64(0), position
	for _, i := range items {
		r, open, err := d.look(ctx, head, i)
		if err != nil {
			return false, err
		}
		if !open {
			if len(send) > 0 {
				break
			}
			done, last = append(done, r), i.position
			continue
		}
		cut, err := d.store.mark(d.queue, markSingle)
		if err != nil {
			return false, err
		}
		// A settlement, and an order that made a transaction fail, go alone.
		alone := r.signed.Kind == entry.KindSettle || cut == i.position
		if len(send) > 0 && (alone || len(send) >= d.size) {
			break
		}
		if len(send) == 0 {
			first = i.position
		}
		send, last = append(send, *r.signed), i.position
		if alone {
			break
		}
	}
	if len(done) > 0 {
		return true, d.store.resolve(d.queue, done, done[len(done)-1].position, false)
	}
	return d.launch(ctx, head, send, first, last)
}

// look decides a request without sending anything, or finds it open. Only
// committed state that is as new as the block that passed the deadline can
// prove that a request came to nothing.
func (d *drain) look(ctx context.Context, head clock, i item) (r resolved, open bool, err error) {
	r = resolved{position: i.position}
	q, err := d.read(i.body)
	if err != nil {
		// Only a broker or a committee can have such a request. Nobody
		// got a receipt of this gateway for it.
		log.Printf("%s queue: position %d has no valid request: %v", queueNames[d.queue], i.position, err)
		return r, false, nil
	}
	r.signed = &q
	if o, err := d.store.outcome(q.Digest); err != nil || o != nil {
		if o != nil {
			r.outcome = *o
		}
		return r, false, err
	}
	if mine, err := d.store.claim(q.Key(), q.Digest); err != nil {
		return r, false, err
	} else if !mine {
		r.outcome = entry.Outcome{State: entry.State_STATE_REFUSED, Height: head.height, Reason: "an earlier request in the queue used the ID"}
		return r, false, nil
	}
	var settled, seen int64
	state := entry.State_STATE_ACCEPTED
	switch {
	case q.Kind == entry.KindPlace:
		settled, seen, err = d.node.opened(ctx, q.DigestHex())
	case d.trade(q):
		state = entry.State_STATE_SETTLED
		settled, seen, err = d.node.trade(ctx, q.Request.Settle.Terms.AcceptId)
	default:
		var c *topics.Command
		if c, seen, err = d.node.command(ctx, d.topic, q.DigestHex()); err == nil && c != nil {
			var closed bool
			r.outcome, closed = commandOutcome(*c)
			return r, !closed, nil
		}
	}
	switch {
	case err != nil:
		return r, false, err
	case settled > 0:
		r.outcome = entry.Outcome{State: state, Height: settled}
		return r, false, nil
	case head.passed(q.Deadline) && seen >= head.height:
		r.outcome = entry.Outcome{State: entry.State_STATE_EXPIRED, Height: seen, Reason: "the deadline passed before the chain took the request"}
		return r, false, nil
	}
	return r, true, nil
}

func (d *drain) trade(q entry.Signed) bool {
	return q.Kind == entry.KindSettle && q.Request.Settle.Terms.AcceptId != ""
}

func commandOutcome(c topics.Command) (o entry.Outcome, closed bool) {
	o = entry.Outcome{Height: c.ResolvedHeight, TxHash: "", Reason: c.Reason}
	for _, e := range c.Effects {
		o.TxHash = e.TxHash
	}
	switch c.State {
	case topics.CommandState_COMMAND_STATE_SUCCEEDED:
		o.State = entry.State_STATE_SETTLED
	case topics.CommandState_COMMAND_STATE_EXPIRED:
		o.State = entry.State_STATE_EXPIRED
	case topics.CommandState_COMMAND_STATE_REJECTED, topics.CommandState_COMMAND_STATE_CANCELLED:
		o.State = entry.State_STATE_REFUSED
	default:
		return o, false
	}
	return o, true
}

// messages are what the relay's own account sends. The chain takes orders from
// anyone, because it checks the signature that comes with them.
func (d *drain) messages(ctx context.Context, send []entry.Signed) (out []sdk.Msg, err error) {
	me := addressOf(d.key)
	for _, q := range send {
		switch {
		case q.Kind == entry.KindPlace && q.Request.Place.MandateId != "":
			p := q.Request.Place
			out = append(out, &agents.MsgSubmitDelegated{Submitter: me, MandateId: p.MandateId, Doc: p.Doc, PublicKey: p.PublicKey, Signature: p.Signature})
		case q.Kind == entry.KindPlace:
			p := q.Request.Place
			out = append(out, &intents.MsgSubmitIntent{Submitter: me, Doc: p.Doc, PublicKey: p.PublicKey, Signature: p.Signature})
		case d.trade(q):
			t := q.Request.Settle.Terms
			out = append(out, &market.MsgSettleQuote{Executor: me, QuoteId: t.QuoteId, AcceptId: t.AcceptId})
		default:
			t := q.Request.Settle.Terms
			body, err := (&market.SettleCommand{Market: t.Market, Number: t.Number, Digest: t.Digest}).Marshal()
			if err != nil {
				return nil, err
			}
			id := q.DigestHex()
			if c, _, err := d.node.command(ctx, d.topic, id); err != nil {
				return nil, err
			} else if c == nil {
				out = append(out, &topics.MsgEnqueue{
					Publisher: me, Topic: d.topic, CommandId: id, Handler: expected.HandlerSettleBatch, HandlerVersion: 1, Body: body, Deadline: t.Deadline,
				})
			}
			out = append(out, &topics.MsgExecute{Executor: me, Topic: d.topic, CommandId: id})
		}
	}
	return out, nil
}

// launch signs a transaction, stores it, and only then sends it.
func (d *drain) launch(ctx context.Context, head clock, send []entry.Signed, first, last uint64) (bool, error) {
	me, err := d.node.account(ctx, addressOf(d.key))
	if err != nil {
		return false, err
	}
	messages, err := d.messages(ctx, send)
	if err != nil {
		return false, err
	}
	if !d.budget.take(head.height, false) {
		return false, nil
	}
	gas := min(d.pace.maxGas, max(d.gas, d.pace.baseGas+uint64(len(send))*d.pace.orderGas))
	tx, err := d.node.build(envelope{
		key: d.key, account: me, gas: gas, fee: feeFor(d.pace.gasPrice, gas), timeout: max(head.height, me.height) + d.pace.timeout, messages: messages,
	})
	if err != nil {
		return false, err
	}
	f := entry.Flight{Tx: tx, AccountSequence: me.sequence, TimeoutHeight: max(head.height, me.height) + d.pace.timeout, First: first, Last: last}
	if err := d.store.setFlight(d.queue, &f); err != nil {
		return false, err
	}
	d.offered, d.missed = time.Time{}, time.Time{}
	return true, d.offer(ctx, &f)
}

// offer sends the stored transaction, now and then again. The same bytes can
// be committed only once.
func (d *drain) offer(ctx context.Context, f *entry.Flight) error {
	if d.now().Sub(d.offered) < d.pace.resend {
		return nil
	}
	d.offered = d.now()
	r, err := d.node.send(ctx, f.Tx)
	if err == nil && r.code != 0 {
		err = fmt.Errorf("the node refuses transaction %s: %s", hashOf(f.Tx), r)
	}
	return err
}

// land finds out what became of the transaction under way.
func (d *drain) land(ctx context.Context, f *entry.Flight) (bool, error) {
	r, err := d.node.find(ctx, hashOf(f.Tx))
	if err != nil {
		return false, err
	}
	if r == nil {
		me, err := d.node.account(ctx, addressOf(d.key))
		switch {
		case err != nil:
			return false, err
		case me.sequence > f.AccountSequence:
			// It was committed, or somebody else uses the key. The index
			// will tell. Without one, looking at each request again does.
			if d.missed.IsZero() {
				d.missed = d.now()
			}
			if d.now().Sub(d.missed) < d.pace.index {
				return false, nil
			}
			return true, d.store.setFlight(d.queue, nil)
		case me.height >= f.TimeoutHeight:
			d.slower()
			return true, d.store.setFlight(d.queue, nil)
		}
		return false, d.offer(ctx, f)
	}
	items, err := d.source.next(ctx, f.First-1, int(f.Last-f.First+1))
	if err != nil {
		return false, err
	}
	var sent []resolved
	for _, i := range items {
		if i.position > f.Last {
			break
		}
		q, err := d.read(i.body)
		if err != nil {
			return false, fmt.Errorf("position %d changed: %w", i.position, err)
		}
		sent = append(sent, resolved{position: i.position, signed: &q})
	}
	if len(sent) == 0 || sent[0].position != f.First || sent[len(sent)-1].position != f.Last {
		return false, fmt.Errorf("the source no longer has positions %d to %d", f.First, f.Last)
	}
	if r.code != 0 {
		return true, d.failed(f, sent, *r)
	}
	only := *sent[0].signed
	if only.Kind == entry.KindSettle && !d.trade(only) {
		c, _, err := d.node.command(ctx, d.topic, only.DigestHex())
		if err != nil {
			return false, err
		}
		if c == nil {
			return false, errors.New("the node does not have the settlement that it committed")
		}
		o, closed := commandOutcome(*c)
		if !closed {
			// It stays at the front until it is settled or its deadline
			// passes.
			if c.LastAttempt != nil {
				d.note(only, c.LastAttempt.Reason)
			}
			d.slower()
			return true, d.store.setFlight(d.queue, nil)
		}
		if o.TxHash == "" {
			o.TxHash = hashOf(f.Tx)
		}
		sent[0].outcome = o
	} else {
		for i := range sent {
			sent[i].outcome = entry.Outcome{State: entry.State_STATE_ACCEPTED, Height: r.height, TxHash: hashOf(f.Tx)}
			if sent[i].signed.Kind == entry.KindSettle {
				sent[i].outcome.State = entry.State_STATE_SETTLED
			}
		}
	}
	d.note(only, "")
	d.gas = 0
	d.faster()
	return true, d.store.resolve(d.queue, sent, f.Last, true)
}

var messageIndex = regexp.MustCompile(`message index: (\d+)`)

// failed handles a transaction that the chain committed as a failure. Nothing
// in it took effect.
func (d *drain) failed(f *entry.Flight, sent []resolved, r result) error {
	log.Printf("%s queue: positions %d to %d failed at height %d: %s", queueNames[d.queue], f.First, f.Last, r.height, r)
	only := sent[0].signed
	command := only.Kind == entry.KindSettle && !d.trade(*only)
	switch {
	case r.is(sdkerrors.ErrOutOfGas) && (d.gas < d.pace.maxGas || len(sent) > 1):
		d.size = max(1, len(sent)/2)
		d.gas = min(d.pace.maxGas, max(d.gas, d.pace.baseGas+uint64(len(sent))*d.pace.orderGas)*2)
		return d.store.setFlight(d.queue, nil)
	case r.is(sdkerrors.ErrWrongSequence, sdkerrors.ErrInsufficientFee, sdkerrors.ErrInsufficientFunds, sdkerrors.ErrTxTimeoutHeight, sdkerrors.ErrTxTooLarge),
		// A relay that may not publish is the operator's fault and not the
		// matcher's.
		command && r.is(pledgeway.ErrUnauthorized):
		d.slower()
		return d.store.setFlight(d.queue, nil)
	case len(sent) > 1:
		// One request spoiled the others. It goes alone, those before it
		// together, and those after it together again.
		bad := 0
		if m := messageIndex.FindStringSubmatch(r.log); m != nil {
			if i, err := strconv.Atoi(m[1]); err == nil && i < len(sent) {
				bad = i
			}
		}
		return errors.Join(d.store.setMark(d.queue, markSingle, sent[bad].position), d.store.setFlight(d.queue, nil))
	}
	sent[0].outcome = entry.Outcome{
		State: entry.State_STATE_REFUSED, Height: r.height, TxHash: hashOf(f.Tx), Codespace: r.codespace, Code: r.code, Reason: clip(r.log, 200),
	}
	return d.store.resolve(d.queue, sent, f.Last, true)
}

func clip(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// cancels does a round over the cancel queue. Each cancel is a transaction of
// its principal, so one that hangs does not hold up the others. They are
// offered in the order of the queue.
func (d *drain) cancels(ctx context.Context) (progress bool, err error) {
	paused, err := d.store.mark(d.queue, markPaused)
	if err != nil {
		return false, err
	}
	position, err := d.store.mark(d.queue, markPosition)
	if err != nil {
		return false, err
	}
	head, err := d.node.head(ctx)
	if err != nil {
		return false, err
	}
	if len(d.sent)+len(d.waiting) > 10*d.pace.window {
		clear(d.sent)
		clear(d.waiting)
	}
	var done []resolved
	var trouble error
	front, open := position, 0
	for after := position; open < d.pace.window; {
		items, err := d.source.next(ctx, after, d.pace.window)
		if err != nil {
			return false, err
		}
		if len(items) == 0 {
			break
		}
		for _, i := range items {
			after = i.position
			if open >= d.pace.window {
				break
			}
			r, closed, err := d.cancel(ctx, head, i, paused != 0)
			if err != nil {
				trouble = err
			}
			if !closed {
				open++
				continue
			}
			if r.outcome.State != entry.State_STATE_UNSPECIFIED {
				done = append(done, r)
			}
			if open == 0 {
				front = i.position
			}
		}
	}
	if front == position && len(done) == 0 {
		return false, trouble
	}
	return true, errors.Join(trouble, d.store.resolve(d.queue, done, front, false))
}

func (d *drain) cancel(ctx context.Context, head clock, i item, paused bool) (r resolved, closed bool, err error) {
	r = resolved{position: i.position}
	q, err := d.read(i.body)
	if err != nil {
		return r, true, fmt.Errorf("position %d has no valid cancel: %w", i.position, err)
	}
	r.signed = &q
	if o, err := d.store.outcome(q.Digest); err != nil || o != nil {
		return r, o != nil, err
	}
	hash := hashOf(q.Request.Cancel.Tx)
	refused := entry.Outcome{State: entry.State_STATE_REFUSED, TxHash: hash}
	found, err := d.node.find(ctx, hash)
	if err != nil {
		return r, false, err
	}
	if found != nil {
		d.note(q, "")
		r.outcome = entry.Outcome{State: entry.State_STATE_CANCELLED, Height: found.height, TxHash: hash}
		if found.code != 0 {
			refused.Height, refused.Codespace, refused.Code, refused.Reason = found.height, found.codespace, found.code, clip(found.log, 200)
			r.outcome = refused
		}
		return r, true, nil
	}
	who, err := d.node.account(ctx, q.Signer)
	if err != nil && !missing(err) {
		return r, false, err
	}
	switch {
	case err == nil && who.sequence > q.Sequence:
		// Wait for the index to show whether it was this one.
		if head.height < who.height || !d.waited(hash) {
			return r, false, nil
		}
		refused.Height, refused.TxHash, refused.Reason = who.height, "", "another transaction used the account's sequence"
		r.outcome = refused
		return r, true, nil
	case err == nil && who.height >= q.Deadline.Height:
		r.outcome = entry.Outcome{State: entry.State_STATE_EXPIRED, Height: who.height, Reason: "the transaction's timeout passed"}
		return r, true, nil
	case err != nil && head.passed(q.Deadline):
		r.outcome = entry.Outcome{State: entry.State_STATE_EXPIRED, Height: head.height, Reason: "the principal has no account"}
		return r, true, nil
	case paused || d.now().Sub(d.sent[hash]) < d.pace.resend || !d.budget.take(head.height, true):
		return r, false, nil
	}
	d.sent[hash] = d.now()
	answer, err := d.node.send(ctx, q.Request.Cancel.Tx)
	if err == nil && answer.code != 0 {
		d.note(q, answer.String())
	}
	return r, false, err
}

// waited reports whether the index had its time since this was first asked.
func (d *drain) waited(hash string) bool {
	first, ok := d.waiting[hash]
	if !ok {
		d.waiting[hash] = d.now()
	}
	return ok && d.now().Sub(first) >= d.pace.index
}
