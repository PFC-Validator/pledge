package main

import (
	"github.com/terra-money/core/v2/cmd/ordergateway/entry"
)

// weight is what a queue has to carry.
type weight struct {
	// requests counts all of it, and alone those that take a transaction of
	// their own.
	requests, alone, bytes int
}

func weigh(q entry.Request) weight {
	l := weight{requests: 1, bytes: q.Size()}
	if q.Settle != nil {
		l.alone = 1
	}
	return l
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
}

// received is the promise for a request with so much ahead of it in this
// gateway's own queue.
func (t *terms) received(q entry.Queue, ahead weight) *entry.Promise {
	if t.ordered[q] {
		return nil
	}
	return t.after(q, ahead)
}

// queued is the promise for a request that is so many positions behind the
// drain. Nothing is known of those positions.
func (t *terms) queued(q entry.Queue, positions uint64) *entry.Promise {
	return t.after(q, weight{requests: int(positions), alone: int(positions)})
}

func (t *terms) after(q entry.Queue, ahead weight) *entry.Promise {
	now := t.clock().height
	if now == 0 {
		return nil
	}
	p := &entry.Promise{Height: now, ByHeight: now + t.pace.promise}
	if q == entry.Queue_QUEUE_CANCEL {
		p.ByHeight += 2 * int64(max(0, ahead.requests-t.stuck())/t.cancels)
		return p
	}
	each := min(t.pace.batch, int((t.pace.maxGas-t.pace.baseGas)/t.pace.orderGas))
	batches := max(upTo(ahead.requests-ahead.alone, each), 2*upTo(ahead.bytes, batchBytes))
	if ahead.requests > ahead.alone && ahead.alone > 0 {
		// Each that goes alone also cuts a batch.
		batches += ahead.alone
	}
	p.ByHeight += txBlocks * int64(batches+ahead.alone)
	if q == entry.Queue_QUEUE_REGULAR {
		p.HoldBlocks = t.pace.hold
	}
	return p
}

// upTo is how many parts of a size there are.
func upTo(n, size int) int { return (n + size - 1) / size }

// aside is the promise for a request that steps aside behind others that are
// not on record yet.
func (t *terms) aside(before int) (height, by int64) {
	now := t.clock().height
	return now, now + t.pace.promise + asideBlocks*int64(before+1)
}
