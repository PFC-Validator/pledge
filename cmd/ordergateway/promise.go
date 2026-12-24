package main

import (
	"errors"
	"fmt"

	"github.com/terra-money/core/v2/cmd/ordergateway/entry"
)

// weight is what a queue has to carry.
type weight struct {
	// requests counts all of it, and alone those that take a transaction of
	// their own. bytes are those of the others.
	requests, alone, bytes int
}

func weigh(q entry.Request) weight {
	if q.Settle != nil {
		return weight{requests: 1, alone: 1}
	}
	return weight{requests: 1, bytes: q.Size()}
}

func (l weight) plus(o weight, times int) weight {
	return weight{l.requests + times*o.requests, l.alone + times*o.alone, l.bytes + times*o.bytes}
}

const (
	// txBlocks is how many blocks a transaction of a queue takes at most. The
	// next one is made when the last one is in a block, which can cost a block
	// more, and every fifth is for what stepped aside.
	txBlocks = 3
	// asideBlocks is the same for one that stepped aside.
	asideBlocks = 2 * (asideTurn + 1)
	// maxHold is for how many blocks a settlement keeps the queue waiting at
	// most, whatever the reason is and whoever's market it is.
	maxHold = 50
	// maxNamed is how many waiting settlements a promise names.
	maxNamed = 32
	// farPromise is the most blocks ahead that a promise is worth something,
	// for a gateway and for an audit that are told nothing else.
	farPromise = 1_000
)

// terms are what a gateway can promise with the pace it sends at. What it
// promises has to hold for every request that is ahead, because a receipt with
// a broken promise is evidence against it.
type terms struct {
	clock func() clock
	pace  pace
	// cancels is how many cancels go in each block, and stuck counts those that
	// the chain does not take yet, which take no room.
	cancels int
	stuck   func() int
	// ordered has the queues in which something else gives the positions.
	ordered map[entry.Queue]bool
	// holds means that settlements can keep others waiting.
	holds bool
	// far is the most blocks ahead that this gateway promises.
	far int64
}

// errPromise refuses a request that the gateway cannot bring in time.
type errPromise struct{ error }

// accept returns the promise for a request, or refuses it when that is worse
// than what the client takes, or nothing that a client could rely on.
func (t *terms) accept(q entry.Signed, ahead weight, waiting []entry.Waiting) (*entry.Promise, error) {
	var p *entry.Promise
	if t != nil {
		p = t.received(q.Queue, ahead, waiting)
	}
	switch {
	case p == nil && q.Latest > 0:
		return nil, errPromise{errors.New("the gateway cannot promise a block for this queue now, and the request has a latest one")}
	case p == nil:
		return nil, nil
	case q.Latest > 0 && p.ByHeight > q.Latest:
		return nil, errPromise{fmt.Errorf("the gateway can promise block %d, and the latest that the request takes is %d", p.ByHeight, q.Latest)}
	case p.ByHeight-p.Height > t.far:
		return nil, errPromise{fmt.Errorf("the queue is so long that the gateway could only promise block %d", p.ByHeight)}
	}
	p.Latest = q.Latest
	return p, nil
}

// received is the promise for a request with so much ahead of it in this
// gateway's own queue.
func (t *terms) received(q entry.Queue, ahead weight, waiting []entry.Waiting) *entry.Promise {
	if t.ordered[q] {
		return nil
	}
	return t.after(q, ahead, waiting, len(waiting) > 0)
}

// queued is the promise for a request that is so many positions behind the
// drain. Nothing is known of those positions, except for the settlements that
// this gateway put there.
func (t *terms) queued(q entry.Queue, positions uint64, waiting []entry.Waiting) *entry.Promise {
	return t.after(q, weight{requests: int(positions), alone: int(positions)}, waiting, positions > 0)
}

func (t *terms) after(q entry.Queue, ahead weight, waiting []entry.Waiting, held bool) *entry.Promise {
	now := t.clock().height
	if now == 0 {
		return nil
	}
	p := &entry.Promise{Height: now, ByHeight: now + t.pace.promise}
	if q == entry.Queue_QUEUE_CANCEL {
		p.ByHeight += 2 * int64(max(0, ahead.requests-t.stuck())/t.cancels)
		return p
	}
	each := min(t.pace.batch, int((t.pace.most()-t.pace.baseGas)/t.pace.orderGas))
	batches := 0
	if rest := ahead.requests - ahead.alone; rest > 0 {
		// A batch ends because it has enough requests, because the next one does
		// not fit, so that both have more bytes than one can, or because the next
		// one goes alone.
		batches = 1 + rest/each + 2*ahead.bytes/batchBytes + ahead.alone
	}
	work := txBlocks * int64(batches+ahead.alone)
	p.ByHeight += work
	if held && t.holds {
		// After each hold the queue is free for as long as it took. So all
		// holds but the last one fit into the time that the work takes.
		p.HoldBlocks = work + maxHold
		p.ByHeight += p.HoldBlocks
		p.Settlements = append(p.Settlements, waiting[:min(len(waiting), maxNamed)]...)
	}
	return p
}

// aside is the promise for a request that steps aside behind others that are
// not on record yet.
func (t *terms) aside(before int) (height, by int64) {
	now := t.clock().height
	return now, now + t.pace.promise + asideBlocks*int64(before+1)
}
