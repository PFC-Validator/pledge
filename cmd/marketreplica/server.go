package main

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/cosmos/gogoproto/jsonpb"

	"github.com/terra-money/core/v2/cmd/marketreplica/feed"
)

const (
	maxDepth   = 500
	maxUpdates = 500
	maxFills   = 100
	maxCandles = 1000
	// trustMode says where the committed results get their authority from. The
	// replica does not check state proofs, so its operator has to run or trust
	// the nodes it reads.
	trustMode = "trusted_node"
)

type server struct {
	store *store
	// silence is how long after the last answer of a node the replica still
	// counts as current.
	silence time.Duration
}

func (s *server) handler() http.Handler {
	mux := http.NewServeMux()
	for path, read := range map[string]func(context.Context, *sql.Tx, *http.Request) (any, error){
		"GET /status":  s.status,
		"GET /book":    s.book,
		"GET /order":   s.order,
		"GET /updates": s.updates,
		"GET /candles": s.candles,
	} {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) { s.answer(w, r, read) })
	}
	mux.HandleFunc("GET /snapshot", s.snapshot)
	return mux
}

type badRequest struct{ error }

// answer runs a read in one snapshot of the database, so that rows and
// positions in an answer belong together.
func (s *server) answer(w http.ResponseWriter, r *http.Request, read func(context.Context, *sql.Tx, *http.Request) (any, error)) {
	ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
	defer cancel()
	out, err := func() (any, error) {
		tx, err := s.store.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		return read(ctx, tx, r)
	}()
	var bad badRequest
	switch {
	case errors.As(err, &bad):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case err != nil:
		log.Printf("%s: %v", r.URL.Path, err)
		http.Error(w, "the database did not answer", http.StatusServiceUnavailable)
	default:
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	}
}

func parameter(r *http.Request, name string, fallback, least, most uint64) (uint64, error) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return fallback, nil
	}
	n, err := strconv.ParseUint(v, 10, 63)
	if err != nil || n < least || n > most {
		return 0, badRequest{fmt.Errorf("%s must be from %d to %d", name, least, most)}
	}
	return n, nil
}

// cursorState is where one topic is.
type cursorState struct {
	Cursor   uint64 `json:"cursor,string"`
	Batch    uint64 `json:"batch,string,omitempty"`
	Height   int64  `json:"height,omitempty"`
	UnixTime int64  `json:"unix_time,omitempty"`
	// Lag is how many positions the source had more, at its last answer.
	Lag            uint64   `json:"lag,string"`
	ContactSeconds *float64 `json:"seconds_since_contact"`
	// Stopped is why the subscription ended, or empty.
	Stopped string `json:"stopped,omitempty"`
}

// sources go with every answer.
type sources struct {
	ChainID   string      `json:"chain_id"`
	Market    string      `json:"market"`
	TrustMode string      `json:"trust_mode"`
	Committed cursorState `json:"committed"`
	Certified cursorState `json:"certified"`
	// Gaps is the history that is missing here.
	Gaps []gap `json:"gaps"`
}

// current reports whether everything the venue committed is known here, but
// for the last moments.
func (s *server) current(at sources) bool {
	c := at.Committed
	return len(at.Gaps) == 0 && c.Lag == 0 && c.Stopped == "" && c.ContactSeconds != nil && *c.ContactSeconds <= s.silence.Seconds()
}

func (s *server) sources(ctx context.Context, tx *sql.Tx) (sources, error) {
	out := sources{ChainID: s.store.market.chainID, Market: s.store.market.id, TrustMode: trustMode}
	for name, state := range map[string]*cursorState{committed: &out.Committed, certified: &out.Certified} {
		if err := tx.QueryRowContext(ctx, `SELECT cursor, batch, height, unix_time, GREATEST(head - cursor, 0), extract(epoch FROM now() - contact_at)::float8, stopped
			FROM subscriptions WHERE name = $1`, name).
			Scan(&state.Cursor, &state.Batch, &state.Height, &state.UnixTime, &state.Lag, &state.ContactSeconds, &state.Stopped); err != nil {
			return out, err
		}
	}
	gaps, err := selectGaps(ctx, tx)
	out.Gaps = gaps
	return out, err
}

func (s *server) status(ctx context.Context, tx *sql.Tx, _ *http.Request) (any, error) {
	return s.sources(ctx, tx)
}

type orderView struct {
	OrderID   string `json:"order_id"`
	Side      string `json:"side"`
	Price     uint64 `json:"price,string"`
	Quantity  uint64 `json:"quantity,string"`
	Remaining uint64 `json:"remaining,string"`
	Priority  uint64 `json:"priority,string"`
}

func side(s feed.Side) string {
	return map[feed.Side]string{feed.Side_SIDE_BUY: "buy", feed.Side_SIDE_SELL: "sell"}[s]
}

func (s *server) book(ctx context.Context, tx *sql.Tx, r *http.Request) (any, error) {
	depth, err := parameter(r, "depth", 50, 1, maxDepth)
	if err != nil {
		return nil, err
	}
	at, err := s.sources(ctx, tx)
	if err != nil {
		return nil, err
	}
	out := struct {
		Sources sources     `json:"sources"`
		Bids    []orderView `json:"bids"`
		Asks    []orderView `json:"asks"`
	}{at, []orderView{}, []orderView{}}
	for _, x := range []struct {
		side  feed.Side
		order string
		into  *[]orderView
	}{{feed.Side_SIDE_BUY, "price DESC", &out.Bids}, {feed.Side_SIDE_SELL, "price", &out.Asks}} {
		orders, err := selectOrders(ctx, tx, `WHERE state = 'open' AND side = $1 ORDER BY `+x.order+`, priority LIMIT $2`, int(x.side), int64(depth))
		if err != nil {
			return nil, err
		}
		for _, o := range orders {
			*x.into = append(*x.into, orderView{o.OrderId, side(o.Side), o.Price, o.Quantity, o.Remaining, o.Priority})
		}
	}
	return out, nil
}

type fillView struct {
	FillID   string `json:"fill_id"`
	Sequence uint64 `json:"sequence,string"`
	Price    uint64 `json:"price,string"`
	Quantity uint64 `json:"quantity,string"`
	Height   int64  `json:"height"`
	UnixTime int64  `json:"unix_time"`
}

type sequencedView struct {
	Position  uint64 `json:"position,string"`
	Batch     uint64 `json:"batch,string"`
	Kind      string `json:"kind"`
	RequestID string `json:"request_id"`
}

// order returns what the venue committed about an order and where the
// committee put it, each by itself.
func (s *server) order(ctx context.Context, tx *sql.Tx, r *http.Request) (any, error) {
	id := r.URL.Query().Get("id")
	if id == "" || len(id) > 256 {
		return nil, badRequest{errors.New("id is required")}
	}
	at, err := s.sources(ctx, tx)
	if err != nil {
		return nil, err
	}
	out := struct {
		Sources sources `json:"sources"`
		// State is open, filled, cancelled, expired or rejected. It is unknown
		// when the answer may be in history that is not here, and none when
		// the venue has committed nothing about the order.
		State     string          `json:"state"`
		Reason    string          `json:"reason,omitempty"`
		Order     *orderView      `json:"order"`
		Fills     []fillView      `json:"fills"`
		Sequenced []sequencedView `json:"sequenced"`
	}{Sources: at, State: "none", Fills: []fillView{}, Sequenced: []sequencedView{}}
	if !s.current(at) {
		out.State = "unknown"
	}
	var o orderView
	var which feed.Side
	err = tx.QueryRowContext(ctx, `SELECT order_id, side, price, quantity, remaining, priority, state, reason FROM orders WHERE order_id = $1`, id).
		Scan(&o.OrderID, &which, &o.Price, &o.Quantity, &o.Remaining, &o.Priority, &out.State, &out.Reason)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if err == nil {
		o.Side = side(which)
		out.Order = &o
	}
	rows, err := tx.QueryContext(ctx, `SELECT fill_id, sequence, price, quantity, height, unix_time FROM fills WHERE buy_order_id = $1 OR sell_order_id = $1 ORDER BY sequence DESC LIMIT $2`, id, maxFills)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var f fillView
		if err := rows.Scan(&f.FillID, &f.Sequence, &f.Price, &f.Quantity, &f.Height, &f.UnixTime); err != nil {
			return nil, err
		}
		out.Fills = append(out.Fills, f)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	positions, err := tx.QueryContext(ctx, `SELECT position, batch, kind, request_id FROM sequenced WHERE order_id = $1 ORDER BY position LIMIT $2`, id, maxFills)
	if err != nil {
		return nil, err
	}
	defer positions.Close()
	for positions.Next() {
		var q sequencedView
		var kind feed.Request_Kind
		var request []byte
		if err := positions.Scan(&q.Position, &q.Batch, &kind, &request); err != nil {
			return nil, err
		}
		q.Kind = map[feed.Request_Kind]string{feed.Request_KIND_PLACE: "place", feed.Request_KIND_CANCEL: "cancel"}[kind]
		q.RequestID = hex.EncodeToString(request)
		out.Sequenced = append(out.Sequenced, q)
	}
	return out, positions.Err()
}

type updateView struct {
	Sequence uint64          `json:"sequence,string"`
	Height   int64           `json:"height"`
	UnixTime int64           `json:"unix_time"`
	Event    json.RawMessage `json:"event"`
}

func (s *server) updates(ctx context.Context, tx *sql.Tx, r *http.Request) (any, error) {
	after, err := parameter(r, "after", 0, 0, 1<<62)
	if err != nil {
		return nil, err
	}
	limit, err := parameter(r, "limit", 100, 1, maxUpdates)
	if err != nil {
		return nil, err
	}
	at, err := s.sources(ctx, tx)
	if err != nil {
		return nil, err
	}
	out := struct {
		Sources sources      `json:"sources"`
		Updates []updateView `json:"updates"`
		// Cursor is the after of the next request. Gap means that what follows
		// it is missing here: take a new book and go on from its cursor.
		Cursor uint64 `json:"cursor,string"`
		Gap    bool   `json:"gap"`
	}{Sources: at, Updates: []updateView{}, Cursor: after}
	rows, err := tx.QueryContext(ctx, `SELECT sequence, height, unix_time, payload FROM entries WHERE sequence > $1 ORDER BY sequence LIMIT $2`, int64(after), int64(limit))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var u updateView
		var payload []byte
		if err := rows.Scan(&u.Sequence, &u.Height, &u.UnixTime, &payload); err != nil {
			return nil, err
		}
		if u.Sequence != out.Cursor+1 {
			out.Gap = true
			break
		}
		var event feed.Event
		if err := event.Unmarshal(payload); err != nil {
			return nil, err
		}
		text, err := (&jsonpb.Marshaler{OrigName: true}).MarshalToString(&event)
		if err != nil {
			return nil, err
		}
		u.Event = json.RawMessage(text)
		out.Updates = append(out.Updates, u)
		out.Cursor = u.Sequence
	}
	return out, rows.Err()
}

type candle struct {
	OpensAt int64  `json:"opens_at"`
	Open    uint64 `json:"open,string"`
	High    uint64 `json:"high,string"`
	Low     uint64 `json:"low,string"`
	Close   uint64 `json:"close,string"`
	// Volume can be more than a uint64.
	Volume string `json:"volume"`
	Fills  uint64 `json:"fills"`
	// Complete is false while fills of this time can be missing here.
	Complete bool `json:"complete"`
}

// candles buckets fills by the time the venue executed them. The execution
// order decides between fills of one second.
func (s *server) candles(ctx context.Context, tx *sql.Tx, r *http.Request) (any, error) {
	seconds, err := parameter(r, "seconds", 60, 1, 7*24*3600)
	if err != nil {
		return nil, err
	}
	now := uint64(time.Now().Unix())
	until, err := parameter(r, "until", now, 0, 1<<40)
	if err != nil {
		return nil, err
	}
	from, err := parameter(r, "from", max(until, 100*seconds)-100*seconds, 0, 1<<40)
	if err != nil {
		return nil, err
	}
	from -= from % seconds
	if until < from || (until-from)/seconds > maxCandles {
		return nil, badRequest{fmt.Errorf("ask for at most %d candles", maxCandles)}
	}
	at, err := s.sources(ctx, tx)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT unix_time / $1 * $1 AS opens_at, (array_agg(price ORDER BY sequence))[1], max(price), min(price),
			(array_agg(price ORDER BY sequence DESC))[1], sum(quantity)::text, count(*)
		FROM fills WHERE unix_time >= $2 AND unix_time < $3 GROUP BY 1 ORDER BY 1`, int64(seconds), int64(from), int64(until))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := struct {
		Sources sources  `json:"sources"`
		Candles []candle `json:"candles"`
	}{at, []candle{}}
	for rows.Next() {
		var c candle
		if err := rows.Scan(&c.OpensAt, &c.Open, &c.High, &c.Low, &c.Close, &c.Volume, &c.Fills); err != nil {
			return nil, err
		}
		end := c.OpensAt + int64(seconds)
		c.Complete = end <= at.Committed.UnixTime && end <= int64(until)
		for _, g := range at.Gaps {
			if g.FromUnixTime < end && g.UntilUnixTime >= c.OpensAt {
				c.Complete = false
			}
		}
		out.Candles = append(out.Candles, c)
	}
	return out, rows.Err()
}

// snapshot serves the last book that the venue committed to, as protobuf. The
// receiver checks it against the chain.
func (s *server) snapshot(w http.ResponseWriter, r *http.Request) {
	var b []byte
	err := s.store.db.QueryRowContext(r.Context(), `SELECT snapshot FROM anchors ORDER BY sequence DESC LIMIT 1`).Scan(&b)
	if errors.Is(err, sql.ErrNoRows) {
		http.Error(w, "the venue has not committed to a book yet", http.StatusNotFound)
		return
	}
	if err != nil {
		log.Printf("snapshot: %v", err)
		http.Error(w, "the database did not answer", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/x-protobuf")
	_, _ = w.Write(b)
}
