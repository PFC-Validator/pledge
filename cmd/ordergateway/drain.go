package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/cmd/ordergateway/admission"
	"github.com/terra-money/core/v2/cmd/ordergateway/entry"
	agents "github.com/terra-money/core/v2/x/agents/types"
	intents "github.com/terra-money/core/v2/x/intents/types"
	market "github.com/terra-money/core/v2/x/marketexecution/types"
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
// is kept for cancels and part for the rest, so that neither can use it up.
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
	rest := b.total - b.cancels
	if b.sent >= b.total || !cancel && b.regular >= rest || cancel && b.sent-b.regular >= b.total-min(rest, 2) {
		return false
	}
	b.sent++
	if !cancel {
		b.regular++
	}
	return true
}

// back returns the room of a cancel that the node refused.
func (b *budget) back(height int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if height == b.height && b.sent > b.regular {
		b.sent--
	}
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
	// window is how many cancels are looked at in a round.
	window int
	// retry is the first pause before something is tried again. It doubles
	// up to maxRetry.
	retry, maxRetry time.Duration
	// hold is for how many blocks a settlement can keep the queue waiting when
	// it is not the market that keeps it. maxHold is the limit for all of them.
	hold int64
	// room is the most gas of a block, as far as it is known. A transaction
	// takes half of it at most, or it could be left out of blocks that have
	// room by what the receipts promise.
	room *atomic.Int64
	// promise is within how many blocks a request with nothing ahead of it is
	// on the chain.
	promise int64
}

// most is the gas that a transaction can have.
func (p pace) most() uint64 {
	if p.room != nil && p.room.Load() > 0 {
		return max(min(p.maxGas, uint64(p.room.Load())/2), p.baseGas+p.orderGas)
	}
	return p.maxGas
}

const (
	// asideTurn is after how many transactions of the queue one that stepped
	// aside has its turn, even when the queue has more.
	asideTurn = 4
	// asideTries is how many of them are looked at in a round.
	asideTries = 20
	// batchBytes is the most that a transaction carries. CometBFT takes 1 MiB
	// by default.
	batchBytes = 500_000
)

// attempt is when something is tried again.
type attempt struct {
	next time.Time
	wait time.Duration
	// claimed means that a settlement had its turn before all others. It has one.
	claimed bool
}

func (a *attempt) later(now time.Time, p pace) {
	a.wait = min(max(2*a.wait, p.retry), p.maxRetry)
	a.next = now.Add(a.wait)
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
	// topic takes the settlements. Only a matcher can make the queue wait.
	topic    string
	matchers []string
	now      func() time.Time

	size    int
	gas     uint64
	offered time.Time
	missed  time.Time
	pause   time.Duration
	until   time.Time

	// launched counts the queue's transactions since the last one that
	// stepped aside. tries has when each of those is tried again, and served
	// when each signer had a turn.
	launched int
	tries    map[string]*attempt
	served   map[string]time.Time
	// held is the settlement at the front, since when it has held the queue, for
	// how many blocks nothing but the settlement was the reason, and the last
	// block that was looked at. Before the height free none can hold the queue
	// again. claimed is the last block in which those that stepped aside were
	// compared with the book.
	held struct {
		position           uint64
		since, spent, last int64
	}
	free, claimed int64
	restored      bool

	// open has the cancels up to cursor that are not done, in their order. A
	// restart reads them again.
	open   []*openCancel
	cursor uint64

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

// noted counts the open requests that the node did not want when it was last
// asked.
func (d *drain) noted() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.notes)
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
// before an earlier one that it would take.
func (d *drain) step(ctx context.Context) (progress bool, err error) {
	if err := d.restore(); err != nil {
		return false, err
	}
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
	head, err := d.node.head(ctx)
	if err != nil {
		return false, err
	}
	if progress, err := d.claim(ctx, head); err != nil || progress {
		return progress, err
	}
	if d.launched >= asideTurn {
		if progress, err := d.aside(ctx, head); err != nil || progress {
			return progress, err
		}
	}
	if progress, err := d.front(ctx, head); err != nil || progress {
		return progress, err
	}
	return d.aside(ctx, head)
}

// front goes on with the queue.
func (d *drain) front(ctx context.Context, head clock) (progress bool, err error) {
	position, err := d.store.mark(d.queue, markPosition)
	if err != nil {
		return false, err
	}
	items, err := d.source.next(ctx, position, d.pace.batch)
	if err != nil || len(items) == 0 {
		return false, err
	}
	var done, send []resolved
	size := 0
	for _, i := range items {
		r, open, err := d.look(ctx, head, i)
		if err != nil {
			return false, err
		}
		if open {
			away, err := d.store.isAside(d.queue, r.signed.SignedDigest)
			if err != nil {
				return false, err
			}
			if away {
				if len(send) == 0 {
					done = append(done, resolved{position: i.position})
				}
				continue
			}
		}
		if !open {
			if len(send) > 0 {
				break
			}
			if err := d.freed(head.height, i.position); err != nil {
				return false, err
			}
			done = append(done, r)
			continue
		}
		// A settlement goes alone.
		alone := r.signed.Kind == entry.KindSettle
		size += len(i.body)
		if len(send) > 0 && (alone || len(send) >= d.size || size > batchBytes) {
			break
		}
		send = append(send, r)
		if alone {
			break
		}
	}
	if len(done) > 0 {
		return true, d.store.resolve(d.queue, done, done[len(done)-1].position, false)
	}
	me, err := d.node.account(ctx, addressOf(d.key))
	if err != nil {
		return false, err
	}
	send, gas, err := d.sift(ctx, head, me, send)
	if err != nil {
		return false, err
	}
	if len(send) == 0 {
		// Either all of them stepped aside, or a settlement waits.
		return !d.now().Before(d.until), nil
	}
	launched, err := d.launch(ctx, head, me, send, gas, false)
	if launched {
		d.launched++
	}
	return launched, err
}

// sift tries requests on the node's state, and sets those aside that the chain
// would refuse. They cost the others nothing that way. It returns what can go
// now, and the gas for it.
func (d *drain) sift(ctx context.Context, head clock, me account, send []resolved) ([]resolved, uint64, error) {
	for len(send) > 0 {
		only := send[0]
		t, err := d.rehearse(ctx, me, send)
		if err != nil {
			return nil, 0, err
		}
		if command(*only.signed) {
			over, err := d.over(head, only)
			if err != nil {
				return nil, 0, err
			}
			// It goes on the topic even when it has to wait there, unless the
			// queue has waited enough for now.
			if !over && (t.ready || !t.known && head.height >= d.free) {
				return send, t.need, nil
			}
			d.note(*only.signed, t.why)
			holds := false
			if !over {
				holds, err = d.holds(ctx, head, only)
			}
			switch {
			case err != nil:
				return nil, 0, err
			case holds && (t.silent || !t.known):
				return send, t.need, nil
			case holds:
				d.until = d.now().Add(d.pace.retry)
				return nil, 0, nil
			}
			if err := d.freed(head.height, only.position); err != nil {
				return nil, 0, err
			}
			return nil, 0, d.store.stepAside(d.queue, only, passing{why: cmp.Or(t.why, "it did not end in the time that it can keep the queue"), recorded: t.known})
		}
		switch {
		case t.Message >= 0 && t.Message < len(send):
			bad := send[t.Message]
			d.note(*bad.signed, t.why)
			if err := d.store.stepAside(d.queue, bad, passing{why: t.why}); err != nil {
				return nil, 0, err
			}
			send = slices.Delete(slices.Clone(send), t.Message, t.Message+1)
		case t.need > d.pace.most() && len(send) > 1:
			send = send[:len(send)/2]
		default:
			return send, t.need, nil
		}
	}
	return nil, 0, nil
}

// trial is what the node expects of a transaction.
type trial struct {
	admission.Trial
	// need is the gas to give it, with something to spare.
	need uint64
	// ready means that a settlement would end now, and known that the topic
	// has it already.
	ready, known bool
	// silent means that the node cannot say.
	silent bool
	why    string
}

// rehearse simulates a transaction. When the node cannot do that, the trial
// has no objection, and the transaction itself will tell.
func (d *drain) rehearse(ctx context.Context, me account, send []resolved) (t trial, err error) {
	messages, err := d.messages(ctx, send)
	if err != nil {
		return t, err
	}
	tx, err := d.node.build(envelope{key: d.key, account: me, gas: d.pace.most(), messages: messages})
	if err != nil {
		return t, err
	}
	t.known = command(*send[0].signed) && len(messages) == 1
	if t.Trial, err = admission.Try(ctx, d.node.txs, tx); err != nil {
		if ctx.Err() != nil {
			return t, ctx.Err()
		}
		t.Trial, t.silent, t.why = admission.Trial{Message: -1}, true, "the node cannot say what would become of it"
		return t, nil
	}
	t.need, t.why = t.Gas+t.Gas/3, clip(t.Refused, 200)
	if !command(*send[0].signed) || t.Refused != "" || len(t.Responses) == 0 {
		return t, nil
	}
	var got topics.MsgExecuteResponse
	if err := got.Unmarshal(t.Responses[len(t.Responses)-1].Value); err != nil {
		return t, err
	}
	_, t.ready = commandOutcome(got.Command)
	if a := got.Command.LastAttempt; a != nil {
		t.why = a.Reason
	}
	return t, nil
}

// holds reports whether a settlement that cannot end yet keeps the queue
// waiting. The design wants it to end before later requests go, and one that
// never ends must not stop everybody. It holds the queue for a few blocks, and
// up to maxHold while the book agrees with it and only the market's owner or
// clock keeps it. After that the queue is free for as long as it was held.
func (d *drain) holds(ctx context.Context, head clock, only resolved) (bool, error) {
	passed := head.height - d.held.last
	d.held.last = head.height
	if !slices.Contains(d.matchers, only.signed.Signer) || head.height < d.free {
		return false, nil
	}
	waits, err := d.node.waits(ctx, only.signed.Request.Settle.Terms, 0)
	if err != nil || waits {
		return waits, err
	}
	d.held.spent += passed
	return d.held.spent < d.pace.hold, nil
}

// over counts the blocks since a settlement came to the front, whatever it and
// the market were like in them. What the state says after each block need not be
// true inside it, so only this ends in any case. Without a matcher's name on it
// a settlement has one try.
func (d *drain) over(head clock, only resolved) (bool, error) {
	if d.held.position != only.position {
		d.held.position, d.held.since, d.held.spent, d.held.last = only.position, head.height, 0, head.height
		if err := d.store.setMarks(d.queue, map[string]uint64{markHeld: only.position, markSince: uint64(head.height)}); err != nil {
			return false, err
		}
	}
	most := int64(1)
	if slices.Contains(d.matchers, only.signed.Signer) {
		most = maxHold
	}
	return head.height-d.held.since >= most, nil
}

// freed ends the time of a settlement at the front. After a hold the queue is
// free for as long as it took.
func (d *drain) freed(height int64, position uint64) error {
	if d.held.position != position {
		return nil
	}
	// What a transaction takes anyway is no hold.
	if took := height - d.held.since; took > txBlocks {
		d.free = max(d.free, height+took)
	}
	d.held.position = 0
	return d.store.setMarks(d.queue, map[string]uint64{markHeld: 0, markFree: uint64(d.free)})
}

// restore goes on with the hold of an earlier run.
func (d *drain) restore() error {
	if d.restored {
		return nil
	}
	position, err := d.store.mark(d.queue, markHeld)
	since, bad := d.store.mark(d.queue, markSince)
	free, worse := d.store.mark(d.queue, markFree)
	if err = errors.Join(err, bad, worse); err != nil {
		return err
	}
	d.held.position, d.held.since, d.held.last, d.free = position, int64(since), int64(since), int64(free)
	d.restored = true
	return nil
}

// claim gives a settlement that stepped aside its turn before all others, as
// soon as the market can take it and the book still gives its result. The queue
// went on without it, and it lost nothing but the wait. When the chain does not
// take it then, it is one of those that stepped aside again.
func (d *drain) claim(ctx context.Context, head clock) (progress bool, err error) {
	if len(d.matchers) == 0 || head.height <= d.claimed {
		return false, nil
	}
	d.claimed = head.height
	all, err := d.store.waiting(d.queue)
	if err != nil {
		return false, err
	}
	for _, a := range all {
		q, err := d.read(a.Body)
		if err != nil {
			return false, fmt.Errorf("position %d changed: %w", a.Position, err)
		}
		if !command(q) || !slices.Contains(d.matchers, q.Signer) {
			continue
		}
		agrees, open, err := d.node.batch(ctx, q.Request.Settle.Terms, 0)
		if err != nil {
			return false, err
		}
		if t := d.tries[string(a.Digest)]; !agrees || !open || t != nil && t.claimed {
			continue
		}
		// This does not count as the turn of the others that stepped aside.
		launched := d.launched
		progress, err := d.attend(ctx, head, resolved{position: a.Position, body: a.Body, signed: &q}, a.OnRecord)
		d.launched = launched
		if t := d.tries[string(a.Digest)]; progress && t != nil {
			t.claimed = true
		}
		return progress, err
	}
	return false, nil
}

// aside gives a turn to what stepped aside. The chain's first refusal is put on
// record in a transaction, and from then on trying costs nothing. What is not
// on record yet comes first, in the order of the queue, because each has a
// promise. Of the others, the signer who waited longest is first.
func (d *drain) aside(ctx context.Context, head clock) (progress bool, err error) {
	all, err := d.store.waiting(d.queue)
	if err != nil || len(all) == 0 {
		return false, err
	}
	if len(d.served) > 10_000 {
		clear(d.served)
	}
	var due []resolved
	recorded := map[uint64]bool{}
	for _, a := range all {
		if t := d.tries[string(a.Digest)]; t != nil && d.now().Before(t.next) {
			continue
		}
		q, err := d.read(a.Body)
		if err != nil {
			return false, fmt.Errorf("position %d changed: %w", a.Position, err)
		}
		due, recorded[a.Position] = append(due, resolved{position: a.Position, body: a.Body, signed: &q}), a.OnRecord
	}
	slices.SortStableFunc(due, func(a, b resolved) int {
		switch x, y := recorded[a.position], recorded[b.position]; {
		case x && y:
			return d.served[a.signed.Signer].Compare(d.served[b.signed.Signer])
		case x:
			return 1
		case y:
			return -1
		}
		return cmp.Compare(a.position, b.position)
	})
	for _, r := range due[:min(len(due), asideTries)] {
		progress, err := d.attend(ctx, head, r, recorded[r.position])
		if err != nil || progress || !d.tries[string(r.signed.SignedDigest)].next.After(d.now()) {
			return progress, err
		}
	}
	return false, nil
}

// attend decides one that stepped aside, or sends it when that can change
// something. Without a transaction left for this block it has its turn again at
// once.
func (d *drain) attend(ctx context.Context, head clock, r resolved, recorded bool) (progress bool, err error) {
	key := string(r.signed.SignedDigest)
	if d.tries[key] == nil {
		d.tries[key] = new(attempt)
	}
	d.served[r.signed.Signer] = d.now()
	now, open, err := d.look(ctx, head, item{r.position, r.body})
	if err != nil {
		return false, err
	}
	if !open {
		delete(d.tries, key)
		d.note(*r.signed, "")
		return true, d.store.resolve(d.queue, []resolved{now}, 0, false)
	}
	me, err := d.node.account(ctx, addressOf(d.key))
	if err != nil {
		return false, err
	}
	send := []resolved{r}
	t, err := d.rehearse(ctx, me, send)
	if err != nil {
		return false, err
	}
	d.note(*r.signed, t.why)
	d.tries[key].later(d.now(), d.pace)
	// What the topic has is on record there. A trial that fails without
	// blaming the message is about the relay.
	if !t.silent && (t.Refused != "" && (t.Message < 0 || recorded) || t.known && !t.ready) {
		return false, nil
	}
	launched, err := d.launch(ctx, head, me, send, t.need, true)
	if launched {
		d.launched = 0
	} else {
		d.tries[key].next = time.Time{}
	}
	return launched, err
}

// look decides a request without sending anything, or finds it open. Only
// committed state that is as new as the block that passed the deadline can
// prove that a request came to nothing.
func (d *drain) look(ctx context.Context, head clock, i item) (r resolved, open bool, err error) {
	r = resolved{position: i.position, body: i.body}
	q, err := d.read(i.body)
	if err != nil {
		// Only a broker or a committee can have such a request. Nobody
		// got a receipt of this gateway for it.
		log.Printf("%s queue: position %d has no valid request: %v", queueNames[d.queue], i.position, err)
		return r, false, nil
	}
	r.signed = &q
	if o, err := d.store.outcome(q.SignedDigest); err != nil || o != nil {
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
	case !command(q):
		state = entry.State_STATE_SETTLED
		settled, seen, err = d.node.trade(ctx, q.Request.Settle.Terms.QuoteId, q.Request.Settle.Terms.AcceptId)
	default:
		var c *topics.Command
		if c, seen, err = d.node.command(ctx, d.topic, q.DigestHex()); err == nil && c != nil {
			if !carriesCommand(d.topic, enqueuedAs(*c), q) {
				r.outcome = entry.Outcome{State: entry.State_STATE_REFUSED, Height: head.height, Reason: c.Publisher + " put another command on the topic under the settlement's ID"}
				return r, false, nil
			}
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

// command reports whether a request is for a settlement through the topic.
func command(q entry.Signed) bool {
	return q.Request.Settle != nil && q.Request.Settle.Terms.AcceptId == ""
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

// enqueued is the command for a settlement that a matcher signed.
func enqueued(topic, publisher string, q entry.Signed) (*topics.MsgEnqueue, error) {
	t := q.Request.Settle.Terms
	body, err := (&market.SettleCommand{Market: t.Market, Number: t.Number, Digest: t.Digest}).Marshal()
	return &topics.MsgEnqueue{
		Publisher: publisher, Topic: topic, CommandId: q.DigestHex(), Handler: expected.HandlerSettleBatch, HandlerVersion: 1, Body: body, Deadline: t.Deadline,
	}, err
}

// enqueuedAs is the message that put a command on its topic.
func enqueuedAs(c topics.Command) topics.MsgEnqueue {
	return topics.MsgEnqueue{Publisher: c.Publisher, Topic: c.Topic, CommandId: c.CommandId, Handler: c.Handler, HandlerVersion: c.HandlerVersion, Body: c.Body, Deadline: c.Deadline}
}

// carriesCommand reports whether a command is the settlement that was signed.
func carriesCommand(topic string, m topics.MsgEnqueue, q entry.Signed) bool {
	want, err := enqueued(topic, m.Publisher, q)
	if err != nil {
		return false
	}
	return m.Topic == want.Topic && m.CommandId == want.CommandId && m.Handler == want.Handler && m.HandlerVersion == want.HandlerVersion &&
		bytes.Equal(m.Body, want.Body) && m.Deadline == want.Deadline
}

// messages are what the relay's own account sends. The chain takes orders from
// anyone, because it checks the signature that comes with them.
func (d *drain) messages(ctx context.Context, send []resolved) (out []sdk.Msg, err error) {
	me := addressOf(d.key)
	for _, r := range send {
		q := *r.signed
		switch {
		case q.Kind == entry.KindPlace && q.Request.Place.MandateId != "":
			p := q.Request.Place
			out = append(out, &agents.MsgSubmitDelegated{Submitter: me, MandateId: p.MandateId, Doc: p.Doc, PublicKey: p.PublicKey, Signature: p.Signature})
		case q.Kind == entry.KindPlace:
			p := q.Request.Place
			out = append(out, &intents.MsgSubmitIntent{Submitter: me, Doc: p.Doc, PublicKey: p.PublicKey, Signature: p.Signature})
		case !command(q):
			t := q.Request.Settle.Terms
			out = append(out, &market.MsgSettleQuote{Executor: me, QuoteId: t.QuoteId, AcceptId: t.AcceptId})
		default:
			m, err := enqueued(d.topic, me, q)
			if err != nil {
				return nil, err
			}
			if c, _, err := d.node.command(ctx, d.topic, m.CommandId); err != nil {
				return nil, err
			} else if c == nil {
				out = append(out, m)
			}
			out = append(out, &topics.MsgExecute{Executor: me, Topic: d.topic, CommandId: m.CommandId})
		}
	}
	return out, nil
}

// launch signs a transaction, stores it, and only then sends it.
func (d *drain) launch(ctx context.Context, head clock, me account, send []resolved, need uint64, aside bool) (bool, error) {
	messages, err := d.messages(ctx, send)
	if err != nil {
		return false, err
	}
	if !d.budget.take(head.height, false) {
		return false, nil
	}
	gas := min(d.pace.most(), max(d.gas, need, d.pace.baseGas+uint64(len(send))*d.pace.orderGas))
	f := entry.Flight{
		AccountSequence: me.sequence, TimeoutHeight: max(head.height, me.height) + d.pace.timeout,
		First: send[0].position, Last: send[len(send)-1].position, Aside: aside,
	}
	if f.Tx, err = d.node.build(envelope{
		key: d.key, account: me, gas: gas, fee: feeFor(d.pace.gasPrice, gas), timeout: f.TimeoutHeight, messages: messages,
	}); err != nil {
		return false, err
	}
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
	sent, err := d.carried(ctx, f)
	if err != nil {
		return false, err
	}
	if r.code != 0 {
		return true, d.failed(f, sent, *r)
	}
	only := *sent[0].signed
	if command(only) {
		c, _, err := d.node.command(ctx, d.topic, only.DigestHex())
		if err != nil {
			return false, err
		}
		if c == nil {
			return false, errors.New("the node does not have the settlement that it committed")
		}
		o, closed := commandOutcome(*c)
		if !closed {
			if c.LastAttempt != nil {
				d.note(only, c.LastAttempt.Reason)
			}
			d.until = d.now().Add(d.pace.retry)
			return true, d.store.setFlight(d.queue, nil)
		}
		if o.TxHash == "" {
			o.TxHash = hashOf(f.Tx)
		}
		if err := d.freed(r.height, f.First); err != nil {
			return false, err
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
	d.gas = 0
	d.faster()
	return true, d.done(f, sent)
}

// done records what a flight brought.
func (d *drain) done(f *entry.Flight, sent []resolved) error {
	for _, r := range sent {
		d.note(*r.signed, "")
		delete(d.tries, string(r.signed.SignedDigest))
	}
	position := f.Last
	if f.Aside {
		position = 0
	}
	return d.store.resolve(d.queue, sent, position, true)
}

// carried returns the requests that a flight has.
func (d *drain) carried(ctx context.Context, f *entry.Flight) (sent []resolved, err error) {
	var items []item
	if !f.Aside {
		if items, err = d.source.next(ctx, f.First-1, int(f.Last-f.First+1)); err != nil {
			return nil, err
		}
	}
	away, err := d.store.waiting(d.queue)
	if err != nil {
		return nil, err
	}
	left := map[string]bool{}
	for _, a := range away {
		left[string(a.Digest)] = !f.Aside
		if f.Aside && a.Position == f.First {
			items = []item{{a.Position, a.Body}}
		}
	}
	for _, i := range items {
		if i.position > f.Last {
			break
		}
		q, err := d.read(i.body)
		if err != nil {
			return nil, fmt.Errorf("position %d changed: %w", i.position, err)
		}
		if !left[string(q.SignedDigest)] {
			sent = append(sent, resolved{position: i.position, body: i.body, signed: &q})
		}
	}
	if len(sent) == 0 || sent[0].position != f.First || sent[len(sent)-1].position != f.Last {
		return nil, fmt.Errorf("the source no longer has positions %d to %d", f.First, f.Last)
	}
	return sent, nil
}

// failed handles a transaction that the chain committed as a failure. Nothing
// in it took effect. Only the failure of its message is about the request, and
// anything else is the relay's own.
func (d *drain) failed(f *entry.Flight, sent []resolved, r result) error {
	log.Printf("%s queue: positions %d to %d failed at height %d: %s", queueNames[d.queue], f.First, f.Last, r.height, r)
	only, hash := sent[0], hashOf(f.Tx)
	index := admission.MessageOf(r.log)
	switch {
	case r.is(sdkerrors.ErrOutOfGas):
		if d.gas >= d.pace.most() && len(sent) == 1 {
			d.gas = 0
			return d.store.stepAside(d.queue, only, passing{why: "it needs more gas than a transaction can have", landed: true})
		}
		d.size = max(1, len(sent)/2)
		d.gas = min(d.pace.most(), max(d.gas, d.pace.baseGas+uint64(len(sent))*d.pace.orderGas)*2)
		return d.store.setFlight(d.queue, nil)
	case index < 0:
		d.slower()
		return d.store.setFlight(d.queue, nil)
	case len(sent) > 1:
		// The others go again without it.
		return d.store.stepAside(d.queue, sent[min(index, len(sent)-1)], passing{why: clip(r.log, 200), landed: true})
	case relayAtFault(*only.signed, r):
		return d.store.stepAside(d.queue, only, passing{why: clip(r.log, 200), landed: true})
	case r.clock().passed(only.signed.Deadline):
		only.outcome = entry.Outcome{State: entry.State_STATE_EXPIRED, Height: r.height, Reason: clip(r.log, 200), RefusedTxHash: hash}
	case r.final(*only.signed):
		only.outcome = entry.Outcome{State: entry.State_STATE_REFUSED, Height: r.height, TxHash: hash, Codespace: r.codespace, Code: r.code, Reason: clip(r.log, 200)}
	default:
		d.note(*only.signed, clip(r.log, 200))
		return d.store.stepAside(d.queue, only, passing{why: clip(r.log, 200), refused: hash, landed: true})
	}
	return d.done(f, []resolved{only})
}

func clip(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// openCancel is a cancel whose end is not known yet.
type openCancel struct {
	resolved
	attempt
	// sent, looked and gone are when it was last sent, when the node was last
	// asked about it, and when the account's sequence was first seen used.
	sent, looked, gone time.Time
}

// cancels does a round over the cancel queue. Each cancel is a transaction of
// its principal, so one that hangs does not hold up the others.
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
	d.cursor = max(d.cursor, position)
	for {
		items, err := d.source.next(ctx, d.cursor, 1000)
		if err != nil {
			return false, err
		}
		if len(items) == 0 {
			break
		}
		for _, i := range items {
			d.cursor = i.position
			q, err := d.read(i.body)
			if err != nil {
				log.Printf("%s queue: position %d has no valid request: %v", queueNames[d.queue], i.position, err)
				continue
			}
			d.open = append(d.open, &openCancel{resolved: resolved{position: i.position, signed: &q}})
		}
	}
	var trouble error
	var done []resolved
	closed, moved := map[uint64]bool{}, map[string]bool{}
	for _, c := range d.round() {
		c.looked = d.now()
		ended, err := d.cancel(ctx, head, c, paused != 0)
		if err != nil {
			trouble = err
			continue
		}
		if ended {
			closed[c.position], moved[c.signed.Signer] = true, true
			done = append(done, c.resolved)
		}
	}
	left := slices.DeleteFunc(slices.Clone(d.open), func(c *openCancel) bool { return closed[c.position] })
	front := d.cursor
	if len(left) > 0 {
		front = left[0].position - 1
	}
	if front <= position && len(done) == 0 {
		return false, trouble
	}
	if err := d.store.resolve(d.queue, done, front, false); err != nil {
		return false, errors.Join(trouble, err)
	}
	d.open = left
	for _, c := range left {
		// The account moved on, so the next one can be right now.
		if moved[c.signed.Signer] {
			c.attempt = attempt{}
		}
	}
	return true, trouble
}

// round chooses the cancels to look at now. Every signer's first one, by the
// account's sequence, comes before anybody's second, and of equals the one that
// waited longest.
func (d *drain) round() []*openCancel {
	type ranked struct {
		*openCancel
		rank int
	}
	var due []ranked
	for _, c := range d.open {
		if !d.now().Before(c.next) {
			due = append(due, ranked{openCancel: c})
		}
	}
	slices.SortStableFunc(due, func(a, b ranked) int { return cmp.Compare(a.signed.Sequence, b.signed.Sequence) })
	before := map[string]int{}
	for i, c := range due {
		due[i].rank = before[c.signed.Signer]
		before[c.signed.Signer]++
	}
	slices.SortStableFunc(due, func(a, b ranked) int { return cmp.Or(cmp.Compare(a.rank, b.rank), a.looked.Compare(b.looked)) })
	out := make([]*openCancel, min(len(due), d.pace.window))
	for i := range out {
		out[i] = due[i].openCancel
	}
	return out
}

func (d *drain) cancel(ctx context.Context, head clock, c *openCancel, paused bool) (ended bool, err error) {
	q := *c.signed
	if o, err := d.store.outcome(q.SignedDigest); err != nil || o != nil {
		return o != nil, err
	}
	hash := hashOf(q.Request.Cancel.Tx)
	refused := entry.Outcome{State: entry.State_STATE_REFUSED, TxHash: hash}
	found, err := d.node.find(ctx, hash)
	if err != nil {
		return false, err
	}
	if found != nil {
		d.note(q, "")
		c.outcome = entry.Outcome{State: entry.State_STATE_CANCELLED, Height: found.height, TxHash: hash}
		if found.code != 0 {
			refused.Height, refused.Codespace, refused.Code, refused.Reason = found.height, found.codespace, found.code, clip(found.log, 200)
			c.outcome = refused
		}
		return true, nil
	}
	who, err := d.node.account(ctx, q.Signer)
	if err != nil && !missing(err) {
		return false, err
	}
	switch {
	case err == nil && who.sequence > q.Sequence:
		// Wait for the index to show whether it was this one.
		if c.gone.IsZero() {
			c.gone = d.now()
		}
		if head.height < who.height || d.now().Sub(c.gone) < d.pace.index {
			return false, nil
		}
		refused.Height, refused.TxHash, refused.Reason = who.height, "", "another transaction used the account's sequence"
		c.outcome = refused
		return true, nil
	case err == nil && who.height >= q.Deadline.Height:
		c.outcome = entry.Outcome{State: entry.State_STATE_EXPIRED, Height: who.height, Reason: "the transaction's timeout passed"}
		return true, nil
	case err != nil && head.passed(q.Deadline):
		c.outcome = entry.Outcome{State: entry.State_STATE_EXPIRED, Height: head.height, Reason: "the principal has no account"}
		return true, nil
	case err != nil:
		// Another gateway can have let it in.
		d.note(q, "the principal has no account")
		c.later(d.now(), d.pace)
		return false, nil
	case paused || d.now().Sub(c.sent) < d.pace.resend || !d.budget.take(head.height, true):
		return false, nil
	}
	c.sent = d.now()
	answer, err := d.node.send(ctx, q.Request.Cancel.Tx)
	if err != nil {
		return false, err
	}
	if answer.code == 0 {
		c.attempt = attempt{}
		return false, nil
	}
	// It takes no room that others need until the node may want it.
	d.budget.back(head.height)
	d.note(q, answer.String())
	c.later(d.now(), d.pace)
	return false, nil
}
