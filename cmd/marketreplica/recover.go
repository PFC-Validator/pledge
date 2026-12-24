package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/terra-money/core/v2/cmd/marketreplica/feed"
	topics "github.com/terra-money/core/v2/x/topics/types"
)

// restore replaces the book with a snapshot. anchor is the topic entry that
// commits to it, which the caller read from the chain and not from whoever
// served the snapshot. Readers see the old book until all of this commits.
func (s *store) restore(ctx context.Context, snapshot feed.Snapshot, anchor topics.Entry) error {
	event, err := s.decode(anchor)
	if err != nil {
		return err
	}
	commitment := event.GetAnchor()
	if commitment == nil || snapshot.Topic != s.market.topic || snapshot.Sequence != anchor.Sequence || anchor.Topic != s.market.topic {
		return fmt.Errorf("entry %d of the topic is not the anchor of the snapshot", snapshot.Sequence)
	}
	digest, err := snapshot.Book.Digest()
	if err != nil {
		return err
	}
	if !bytes.Equal(digest, commitment.Digest) || snapshot.Book.ChainId != s.market.chainID || snapshot.Book.Market != s.market.id {
		return errors.New("the snapshot is not the book that the venue committed to")
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		at, err := lock(ctx, tx, committed)
		if err != nil {
			return err
		}
		if anchor.Sequence <= at.cursor {
			return fmt.Errorf("the snapshot is at %d and this replica at %d already", anchor.Sequence, at.cursor)
		}
		// An order that is open here and not in the snapshot ended in the gap.
		if _, err := tx.ExecContext(ctx, `UPDATE orders SET state = 'unknown' WHERE state = 'open'`); err != nil {
			return err
		}
		for _, o := range snapshot.Book.Orders {
			n, err := affected(tx.ExecContext(ctx, `INSERT INTO orders AS o (order_id, side, price, quantity, remaining, priority, state, sequence)
				VALUES ($1, $2, $3, $4, $5, $6, 'open', $7)
				ON CONFLICT (order_id) DO UPDATE SET state = 'open', remaining = excluded.remaining, sequence = excluded.sequence
				WHERE o.state = 'unknown' AND o.side = excluded.side AND o.price = excluded.price AND o.quantity = excluded.quantity AND o.priority = excluded.priority AND o.remaining >= excluded.remaining`,
				o.OrderId, int(o.Side), num(o.Price), num(o.Quantity), num(o.Remaining), num(o.Priority), int64(anchor.Sequence)))
			if err != nil {
				return err
			}
			if n == 0 {
				return fmt.Errorf("order %.80q of the snapshot contradicts what was replicated before", o.OrderId)
			}
		}
		loaded, err := s.book(ctx, tx)
		if err != nil {
			return err
		}
		if again, err := loaded.Digest(); err != nil || !bytes.Equal(again, digest) {
			return fmt.Errorf("the loaded book differs from the snapshot (%v)", err)
		}
		entry, err := entryDigest(anchor)
		if err != nil {
			return err
		}
		if err := insertEntry(ctx, tx, anchor, entry); err != nil {
			return err
		}
		if anchor.Sequence > at.cursor+1 {
			if _, err := tx.ExecContext(ctx, `INSERT INTO gaps (last, first, from_time, until_time) VALUES ($1, $2, $3, $4)`,
				int64(anchor.Sequence)-1, int64(at.cursor)+1, at.time, anchor.UnixTime); err != nil {
				return err
			}
		}
		if err := s.saveSnapshot(ctx, tx, snapshot); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE subscriptions SET cursor = $2, height = $3, unix_time = $4, stopped = '' WHERE name = $1`,
			committed, int64(anchor.Sequence), anchor.Height, anchor.UnixTime)
		return err
	})
}

type gap struct {
	First uint64 `json:"first,string"`
	Last  uint64 `json:"last,string"`
	// FromUnixTime and UntilUnixTime are the times of the entries around it.
	FromUnixTime  int64 `json:"from_unix_time"`
	UntilUnixTime int64 `json:"until_unix_time"`
}

func selectGaps(ctx context.Context, q querier) ([]gap, error) {
	rows, err := q.QueryContext(ctx, `SELECT first, last, from_time, until_time FROM gaps ORDER BY last`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []gap{}
	for rows.Next() {
		var g gap
		if err := rows.Scan(&g.First, &g.Last, &g.FromUnixTime, &g.UntilUnixTime); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// backfill puts archived entries into the start of a gap. It adds fills and
// the outcome of orders, and never touches an order of the live book.
func (s *store) backfill(ctx context.Context, last uint64, entries []topics.Entry) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		var g gap
		if err := tx.QueryRowContext(ctx, `SELECT first, last, from_time, until_time FROM gaps WHERE last = $1 FOR UPDATE`, int64(last)).
			Scan(&g.First, &g.Last, &g.FromUnixTime, &g.UntilUnixTime); err != nil {
			return err
		}
		for _, e := range entries {
			digest, err := entryDigest(e)
			if err != nil {
				return err
			}
			if e.Sequence < g.First || e.Sequence > g.Last {
				// The entries on both sides of the gap tie the archive to the
				// history that is here.
				if err := sameEntry(ctx, tx, e.Sequence, digest); err != nil {
					return fmt.Errorf("archived entry %d: %w", e.Sequence, err)
				}
				continue
			}
			if e.Topic != s.market.topic || e.Sequence != g.First || e.UnixTime < g.FromUnixTime || e.UnixTime > g.UntilUnixTime {
				return fmt.Errorf("archived entry %d does not fit into the gap at %d", e.Sequence, g.First)
			}
			event, err := s.decode(e)
			if err != nil {
				return fmt.Errorf("archived entry %d: %w", e.Sequence, err)
			}
			if err := insertEntry(ctx, tx, e, digest); err != nil {
				return err
			}
			if err := s.remember(ctx, tx, e, event); err != nil {
				return fmt.Errorf("archived entry %d: %w", e.Sequence, err)
			}
			g.First, g.FromUnixTime = e.Sequence+1, e.UnixTime
		}
		if g.First <= g.Last {
			_, err := tx.ExecContext(ctx, `UPDATE gaps SET first = $2, from_time = $3 WHERE last = $1`, int64(g.Last), int64(g.First), g.FromUnixTime)
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM gaps WHERE last = $1`, int64(g.Last)); err != nil {
			return err
		}
		var unknown int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM orders WHERE state = 'unknown' AND NOT EXISTS (SELECT 1 FROM gaps)`).Scan(&unknown); err != nil {
			return err
		}
		if unknown > 0 {
			return fmt.Errorf("the archive does not say what became of %d orders", unknown)
		}
		return nil
	})
}

// remember applies an old event. An order that is not in state unknown has
// newer facts already.
func (s *store) remember(ctx context.Context, tx *sql.Tx, e topics.Entry, event *feed.Event) error {
	switch c := event.Change.(type) {
	case *feed.Event_Placed:
		p := c.Placed
		_, err := tx.ExecContext(ctx, `INSERT INTO orders (order_id, side, price, quantity, remaining, priority, state, sequence)
			VALUES ($1, $2, $3, $4, $4, $5, 'unknown', $6) ON CONFLICT DO NOTHING`, p.OrderId, int(p.Side), num(p.Price), num(p.Quantity), num(p.Priority), int64(e.Sequence))
		return err
	case *feed.Event_Traded:
		t := c.Traded
		if err := insertFill(ctx, tx, e, t); err != nil {
			return err
		}
		for id, remaining := range map[string]uint64{t.BuyOrderId: t.BuyRemaining, t.SellOrderId: t.SellRemaining} {
			if _, err := tx.ExecContext(ctx, `UPDATE orders SET remaining = $2, sequence = $3, state = CASE WHEN $2::numeric = 0 THEN 'filled' ELSE state END
				WHERE order_id = $1 AND state = 'unknown'`, id, num(remaining), int64(e.Sequence)); err != nil {
				return err
			}
		}
		return nil
	case *feed.Event_Closed:
		state, err := outcome(c.Closed)
		if err != nil {
			return err
		}
		n, err := affected(tx.ExecContext(ctx, `UPDATE orders SET state = $2, reason = $3, remaining = $4, sequence = $5 WHERE order_id = $1 AND state = 'unknown'`,
			c.Closed.OrderId, state, c.Closed.Reason, num(c.Closed.Remaining), int64(e.Sequence)))
		if err != nil || n == 1 {
			return err
		}
		return insertClosed(ctx, tx, e, c.Closed, state)
	}
	return nil
}
