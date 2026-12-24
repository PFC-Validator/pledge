package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"math"
	"strconv"

	_ "github.com/lib/pq"

	"github.com/terra-money/core/v2/cmd/marketreplica/feed"
	topics "github.com/terra-money/core/v2/x/topics/types"
)

const (
	committed = "committed"
	certified = "certified"

	schemaVersion = 1
)

//go:embed schema.sql
var schema string

// market is what a database is for. One database has one market.
type market struct{ chainID, id, topic string }

// store applies verified data to PostgreSQL.
type store struct {
	db     *sql.DB
	market market
	// beforeCommit and afterCommit are where a test crashes the process.
	beforeCommit, afterCommit func()
}

// stopError ends a subscription at its last verified position. Everything
// else is a fault that a retry can cure.
type stopError struct {
	reason string
	// good is how many items before the bad one can be applied.
	good int
}

func (e *stopError) Error() string { return e.reason }

func stopf(format string, args ...any) error { return &stopError{reason: fmt.Sprintf(format, args...)} }

func openStore(ctx context.Context, dsn string, m market) (*store, error) {
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return nil, err
	}
	s := &store{db: db, market: m, beforeCommit: func() {}, afterCommit: func() {}}
	if err := s.prepare(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *store) prepare(ctx context.Context) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		// Two processes that start together would both create the tables.
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext('marketreplica'))`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, schema); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO replica (version, chain_id, market, topic) VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING`,
			schemaVersion, s.market.chainID, s.market.id, s.market.topic); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO subscriptions (name) VALUES ($1), ($2) ON CONFLICT DO NOTHING`, committed, certified); err != nil {
			return err
		}
		var version int
		var have market
		if err := tx.QueryRowContext(ctx, `SELECT version, chain_id, market, topic FROM replica`).Scan(&version, &have.chainID, &have.id, &have.topic); err != nil {
			return err
		}
		if version != schemaVersion || have != s.market {
			return fmt.Errorf("the database is version %d for market %q of chain %q on topic %q", version, have.id, have.chainID, have.topic)
		}
		return nil
	})
}

func (s *store) write(ctx context.Context, do func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := do(tx); err != nil {
		return err
	}
	s.beforeCommit()
	if err := tx.Commit(); err != nil {
		return err
	}
	s.afterCommit()
	return nil
}

// position locks a subscription and returns where it is.
type position struct {
	cursor, batch uint64
	digest        []byte
	time          int64
}

func lock(ctx context.Context, tx *sql.Tx, name string) (p position, err error) {
	err = tx.QueryRowContext(ctx, `SELECT cursor, batch, digest, unix_time FROM subscriptions WHERE name = $1 FOR UPDATE`, name).
		Scan(&p.cursor, &p.batch, &p.digest, &p.time)
	return p, err
}

func (s *store) cursor(ctx context.Context, name string) (cursor, batch uint64, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT cursor, batch FROM subscriptions WHERE name = $1`, name).Scan(&cursor, &batch)
	return cursor, batch, err
}

// contact records how far the source is, and clears or sets why the
// subscription stopped.
func (s *store) contact(ctx context.Context, name string, head uint64, stopped string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE subscriptions SET head = GREATEST(head, $2, cursor), contact_at = now(), stopped = $3 WHERE name = $1`,
		name, int64(min(head, math.MaxInt64)), stopped)
	return err
}

// prefixed applies items, or the good ones before a bad one.
func prefixed[T any](items []T, apply func([]T) error) error {
	err := apply(items)
	var stop *stopError
	if errors.As(err, &stop) && stop.good > 0 {
		if retry := apply(items[:stop.good]); retry != nil {
			return retry
		}
	}
	return err
}

func entryDigest(e topics.Entry) ([]byte, error) {
	b, err := e.Marshal()
	h := sha256.Sum256(b)
	return h[:], err
}

// applyEntries records entries, changes the book and advances the cursor, in
// one transaction.
func (s *store) applyEntries(ctx context.Context, entries []topics.Entry) error {
	return prefixed(entries, func(entries []topics.Entry) error {
		return s.write(ctx, func(tx *sql.Tx) error {
			at, err := lock(ctx, tx, committed)
			if err != nil {
				return err
			}
			for i, e := range entries {
				advanced, err := s.applyEntry(ctx, tx, at, e)
				var stop *stopError
				if errors.As(err, &stop) {
					return &stopError{reason: fmt.Sprintf("entry %d: %s", e.Sequence, stop.reason), good: i}
				}
				if err != nil {
					return err
				}
				if advanced {
					at.cursor, at.time = e.Sequence, e.UnixTime
				}
			}
			return nil
		})
	})
}

func (s *store) applyEntry(ctx context.Context, tx *sql.Tx, at position, e topics.Entry) (bool, error) {
	digest, err := entryDigest(e)
	if err != nil {
		return false, err
	}
	if e.Topic != s.market.topic {
		return false, stopf("is of topic %.80q", e.Topic)
	}
	if e.Sequence <= at.cursor {
		return false, sameEntry(ctx, tx, e.Sequence, digest)
	}
	if e.Sequence != at.cursor+1 {
		return false, stopf("does not follow %d", at.cursor)
	}
	if e.UnixTime < at.time {
		return false, stopf("is older than the one before it")
	}
	event, err := s.decode(e)
	if err != nil {
		return false, err
	}
	if err := insertEntry(ctx, tx, e, digest); err != nil {
		return false, err
	}
	if err := s.change(ctx, tx, e, event); err != nil {
		return false, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE subscriptions SET cursor = $2, height = $3, unix_time = $4 WHERE name = $1`, committed, int64(e.Sequence), e.Height, e.UnixTime)
	return err == nil, err
}

// sameEntry checks a replay. An entry from before a snapshot is not known.
func sameEntry(ctx context.Context, tx *sql.Tx, sequence uint64, digest []byte) error {
	var have []byte
	err := tx.QueryRowContext(ctx, `SELECT digest FROM entries WHERE sequence = $1`, int64(sequence)).Scan(&have)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err == nil && !bytes.Equal(have, digest) {
		return stopf("has another content than before")
	}
	return err
}

func insertEntry(ctx context.Context, tx *sql.Tx, e topics.Entry, digest []byte) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO entries (sequence, digest, payload, height, unix_time) VALUES ($1, $2, $3, $4, $5)`,
		int64(e.Sequence), digest, e.Payload, e.Height, e.UnixTime)
	return err
}

func (s *store) decode(e topics.Entry) (*feed.Event, error) {
	commitment := sha256.Sum256(e.Payload)
	switch {
	case e.Sequence > math.MaxInt64:
		return nil, stopf("has a sequence that is too large")
	case e.Kind != topics.EntryKind_ENTRY_KIND_EVENT || e.Schema != feed.EventSchema:
		return nil, stopf("has the unknown schema %.80q", e.Schema)
	case !bytes.Equal(e.Commitment, commitment[:]):
		return nil, stopf("does not match its commitment")
	}
	event := &feed.Event{}
	if err := event.Unmarshal(e.Payload); err != nil {
		return nil, stopf("cannot be decoded: %v", err)
	}
	if event.ChainId != s.market.chainID || event.Market != s.market.id {
		return nil, stopf("is of market %.80q on chain %.80q", event.Market, event.ChainId)
	}
	return event, nil
}

// num passes a uint64 to a numeric column. The driver takes no more than an
// int64.
func num(v uint64) string { return strconv.FormatUint(v, 10) }

func affected(res sql.Result, err error) (int64, error) {
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// change applies an event to the book. The venue's own numbers have to add
// up, or this is not the book it has.
func (s *store) change(ctx context.Context, tx *sql.Tx, e topics.Entry, event *feed.Event) error {
	switch c := event.Change.(type) {
	case *feed.Event_Placed:
		p := c.Placed
		if p.OrderId == "" || p.Quantity == 0 || p.Price == 0 || p.Side != feed.Side_SIDE_BUY && p.Side != feed.Side_SIDE_SELL {
			return stopf("places an incomplete order")
		}
		n, err := affected(tx.ExecContext(ctx, `INSERT INTO orders (order_id, side, price, quantity, remaining, priority, state, sequence)
			VALUES ($1, $2, $3, $4, $4, $5, 'open', $6) ON CONFLICT DO NOTHING`, p.OrderId, int(p.Side), num(p.Price), num(p.Quantity), num(p.Priority), int64(e.Sequence)))
		if err == nil && n == 0 {
			return stopf("places order %.80q again", p.OrderId)
		}
		return err
	case *feed.Event_Traded:
		return s.trade(ctx, tx, e, c.Traded)
	case *feed.Event_Closed:
		return s.close(ctx, tx, e, c.Closed)
	case *feed.Event_Anchor:
		return s.anchor(ctx, tx, e, c.Anchor)
	}
	return stopf("has an unknown change")
}

func (s *store) trade(ctx context.Context, tx *sql.Tx, e topics.Entry, t *feed.Traded) error {
	if err := insertFill(ctx, tx, e, t); err != nil {
		return err
	}
	for _, side := range []struct {
		order     string
		side      feed.Side
		remaining uint64
		limit     string
	}{
		{t.BuyOrderId, feed.Side_SIDE_BUY, t.BuyRemaining, "price >= $5"},
		{t.SellOrderId, feed.Side_SIDE_SELL, t.SellRemaining, "price <= $5"},
	} {
		n, err := affected(tx.ExecContext(ctx, `UPDATE orders SET remaining = $3, sequence = $6, state = CASE WHEN $3::numeric = 0 THEN 'filled' ELSE state END
			WHERE order_id = $1 AND side = $2 AND state = 'open' AND remaining = $3::numeric + $4::numeric AND `+side.limit,
			side.order, int(side.side), num(side.remaining), num(t.Quantity), num(t.Price), int64(e.Sequence)))
		if err != nil {
			return err
		}
		if n == 0 {
			return stopf("trades order %.80q, which has another side, price, state or remainder here", side.order)
		}
	}
	return nil
}

func insertFill(ctx context.Context, tx *sql.Tx, e topics.Entry, t *feed.Traded) error {
	if t.FillId == "" || t.Quantity == 0 || t.Price == 0 {
		return stopf("has an incomplete fill")
	}
	n, err := affected(tx.ExecContext(ctx, `INSERT INTO fills (fill_id, sequence, price, quantity, buy_order_id, sell_order_id, height, unix_time)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8) ON CONFLICT DO NOTHING`,
		t.FillId, int64(e.Sequence), num(t.Price), num(t.Quantity), t.BuyOrderId, t.SellOrderId, e.Height, e.UnixTime))
	if err == nil && n == 0 {
		return stopf("repeats fill %.80q", t.FillId)
	}
	return err
}

func outcome(c *feed.Closed) (string, error) {
	switch c.Outcome {
	case feed.Outcome_OUTCOME_CANCELLED:
		return "cancelled", nil
	case feed.Outcome_OUTCOME_EXPIRED:
		return "expired", nil
	case feed.Outcome_OUTCOME_REJECTED:
		return "rejected", nil
	}
	return "", stopf("closes order %.80q without an outcome", c.OrderId)
}

func (s *store) close(ctx context.Context, tx *sql.Tx, e topics.Entry, c *feed.Closed) error {
	state, err := outcome(c)
	if err != nil {
		return err
	}
	if state != "rejected" {
		n, err := affected(tx.ExecContext(ctx, `UPDATE orders SET state = $2, reason = $3, sequence = $4 WHERE order_id = $1 AND state = 'open' AND remaining = $5`,
			c.OrderId, state, c.Reason, int64(e.Sequence), num(c.Remaining)))
		if err != nil || n == 1 {
			return err
		}
	}
	return insertClosed(ctx, tx, e, c, state)
}

// insertClosed records the end of an order that was never in this book. It
// keeps a later placement from opening it.
func insertClosed(ctx context.Context, tx *sql.Tx, e topics.Entry, c *feed.Closed, state string) error {
	n, err := affected(tx.ExecContext(ctx, `INSERT INTO orders (order_id, side, price, quantity, remaining, priority, state, reason, sequence)
		VALUES ($1, 0, 0, 0, $2, 0, $3, $4, $5) ON CONFLICT DO NOTHING`, c.OrderId, num(c.Remaining), state, c.Reason, int64(e.Sequence)))
	if err == nil && n == 0 {
		return stopf("closes order %.80q, which is in another state here", c.OrderId)
	}
	return err
}

type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func (s *store) book(ctx context.Context, q querier) (feed.Book, error) {
	orders, err := selectOrders(ctx, q, `WHERE state = 'open' ORDER BY priority, order_id`)
	return feed.Book{ChainId: s.market.chainID, Market: s.market.id, Orders: orders}, err
}

func selectOrders(ctx context.Context, q querier, where string, args ...any) ([]feed.Order, error) {
	rows, err := q.QueryContext(ctx, `SELECT order_id, side, price, quantity, remaining, priority FROM orders `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []feed.Order
	for rows.Next() {
		var o feed.Order
		if err := rows.Scan(&o.OrderId, &o.Side, &o.Price, &o.Quantity, &o.Remaining, &o.Priority); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// anchor compares the book with the venue's and keeps it as the snapshot that
// others can start from.
func (s *store) anchor(ctx context.Context, tx *sql.Tx, e topics.Entry, a *feed.Anchor) error {
	book, err := s.book(ctx, tx)
	if err != nil {
		return err
	}
	digest, err := book.Digest()
	if err != nil {
		return err
	}
	if !bytes.Equal(digest, a.Digest) {
		return stopf("commits to another book than the one here")
	}
	return s.saveSnapshot(ctx, tx, feed.Snapshot{Book: book, Topic: e.Topic, Sequence: e.Sequence})
}

func (s *store) saveSnapshot(ctx context.Context, tx *sql.Tx, snapshot feed.Snapshot) error {
	b, err := snapshot.Marshal()
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM anchors`); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO anchors (sequence, snapshot) VALUES ($1, $2)`, int64(snapshot.Sequence), b)
	return err
}

// applyBatches verifies certified batches and records which request has which
// position. They never change the book.
func (s *store) applyBatches(ctx context.Context, committee feed.Committee, batches []feed.Batch) error {
	return prefixed(batches, func(batches []feed.Batch) error {
		return s.write(ctx, func(tx *sql.Tx) error {
			row, err := lock(ctx, tx, certified)
			if err != nil {
				return err
			}
			at := feed.Position{Batch: row.batch, Last: row.cursor, Digest: row.digest}
			for i, b := range batches {
				if b.Checkpoint.Batch <= at.Batch {
					err = sameCheckpoint(ctx, tx, b.Checkpoint)
				} else {
					at, err = s.applyBatch(ctx, tx, committee, at, b)
				}
				var stop *stopError
				if errors.As(err, &stop) {
					return &stopError{reason: fmt.Sprintf("batch %d: %s", b.Checkpoint.Batch, stop.reason), good: i}
				}
				if err != nil {
					return err
				}
			}
			_, err = tx.ExecContext(ctx, `UPDATE subscriptions SET cursor = $2, batch = $3, digest = $4 WHERE name = $1`, certified, int64(at.Last), int64(at.Batch), at.Digest)
			return err
		})
	})
}

func sameCheckpoint(ctx context.Context, tx *sql.Tx, c feed.Checkpoint) error {
	digest, err := c.Digest()
	if err != nil {
		return err
	}
	var have []byte
	if err := tx.QueryRowContext(ctx, `SELECT digest FROM checkpoints WHERE batch = $1`, int64(c.Batch)).Scan(&have); err != nil {
		return err
	}
	if !bytes.Equal(have, digest) {
		return stopf("conflicts with the one that was verified before")
	}
	return nil
}

func (s *store) applyBatch(ctx context.Context, tx *sql.Tx, committee feed.Committee, at feed.Position, b feed.Batch) (feed.Position, error) {
	next, requests, err := committee.Verify(s.market.chainID, s.market.id, at, b)
	if err != nil {
		return at, stopf("%v", err)
	}
	if next.Last > math.MaxInt64 {
		return at, stopf("the position is too large")
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO checkpoints (batch, digest) VALUES ($1, $2)`, int64(next.Batch), next.Digest); err != nil {
		return at, err
	}
	for i, r := range requests {
		id := sha256.Sum256(b.Requests[i])
		if r.ChainId != s.market.chainID || r.Market != s.market.id {
			return at, stopf("a request is of market %.80q", r.Market)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO sequenced (position, batch, epoch, request_id, order_id, kind) VALUES ($1, $2, $3, $4, $5, $6)`,
			int64(b.Checkpoint.First)+int64(i), int64(next.Batch), int64(b.Checkpoint.Epoch), id[:], r.OrderId, int(r.Kind)); err != nil {
			return at, err
		}
	}
	return next, nil
}
