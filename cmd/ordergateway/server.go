package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/cosmos/cosmos-sdk/codec"
	"github.com/cosmos/gogoproto/proto"

	"github.com/terra-money/core/v2/cmd/ordergateway/admission"
	"github.com/terra-money/core/v2/cmd/ordergateway/entry"
	market "github.com/terra-money/core/v2/x/marketexecution/types"
	topics "github.com/terra-money/core/v2/x/topics/types"
)

// server is what clients talk to.
type server struct {
	rules  entry.Rules
	limits limits
	store  *store
	node   *node
	keys   entry.KeySet
	drains map[entry.Queue]*drain
	// topic is the one that /v1/stream follows.
	topic string
	poll  time.Duration
	// checker asks the node whether the chain would take a new request.
	checker *admission.Checker
	// blocks and ahead are how far away a deadline can be.
	blocks int64
	ahead  time.Duration

	mu   sync.Mutex
	seen clock
	// received is how long clients waited for a receipt.
	received samples
}

func (s *server) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/requests", s.submit)
	mux.HandleFunc("GET /v1/requests/{signer}/{kind}/{id}", s.status)
	mux.HandleFunc("GET /v1/orders/{id}", s.order)
	mux.HandleFunc("GET /v1/market", s.market)
	mux.HandleFunc("GET /v1/queues", s.queues)
	mux.HandleFunc("GET /v1/log/{queue}", s.log)
	mux.HandleFunc("GET /v1/keys", func(w http.ResponseWriter, _ *http.Request) { reply(w, http.StatusOK, s.keys) })
	mux.HandleFunc("GET /v1/stream", s.stream)
	return mux
}

// admin is served on another address, for the operator alone.
func (s *server) admin() http.Handler {
	mux := http.NewServeMux()
	for action, on := range map[string]uint64{"pause": 1, "resume": 0} {
		mux.HandleFunc("POST /v1/"+action+"/{queue}", func(w http.ResponseWriter, r *http.Request) {
			q, err := queueNamed(r.PathValue("queue"))
			if err != nil {
				refuse(w, http.StatusNotFound, err)
				return
			}
			if err := s.store.setMark(q, markPaused, on); err != nil {
				internal(w, err)
				return
			}
			log.Printf("%s queue: %s", queueNames[q], action)
			w.WriteHeader(http.StatusNoContent)
		})
	}
	return mux
}

func reply(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func refuse(w http.ResponseWriter, code int, err error) {
	reply(w, code, map[string]string{"error": err.Error()})
}

// internal hides the cause from the client and tells the operator.
func internal(w http.ResponseWriter, err error) {
	log.Print(err)
	refuse(w, http.StatusServiceUnavailable, errors.New("the gateway cannot answer now"))
}

// encoded is a protobuf message for clients that verify it, with its JSON for
// people that read it.
type encoded struct {
	Bytes []byte          `json:"bytes"`
	JSON  json.RawMessage `json:"json"`
}

func encode(m interface {
	proto.Message
	Marshal() ([]byte, error)
}) (encoded, error) {
	b, err := m.Marshal()
	if err != nil {
		return encoded{}, err
	}
	j, err := codec.ProtoMarshalJSON(m, nil)
	return encoded{b, j}, err
}

// answer is the state of one request.
type answer struct {
	Queue    string `json:"queue"`
	Sequence uint64 `json:"sequence,string"`
	Digest   string `json:"digest"`
	// Status is received, queued, sequenced, or that of the outcome.
	Status string `json:"status"`
	// Receipts are signed entry.SignedReceipt messages, oldest first.
	Receipts []encoded `json:"receipts"`
	// Proof is an entry.Inclusion, when a committee orders the queue.
	Proof *encoded `json:"proof,omitempty"`
	// Note is what the node last said about an open request. It is not
	// signed and proves nothing.
	Note string `json:"note,omitempty"`
}

func (s *server) answer(key string) (answer, error) {
	st, err := s.store.find(key)
	if err != nil {
		return answer{}, err
	}
	e := st.record.Entry
	a := answer{Queue: queueNames[e.Queue], Sequence: e.Sequence, Digest: hex.EncodeToString(e.Digest), Status: "received"}
	for _, r := range st.receipts {
		b, err := encode(&r)
		if err != nil {
			return a, err
		}
		a.Receipts = append(a.Receipts, b)
	}
	if st.record.Queued != nil {
		a.Status = "queued"
	}
	if st.proof != nil {
		b, err := encode(st.proof)
		if err != nil {
			return a, err
		}
		a.Status, a.Proof = "sequenced", &b
	}
	if st.outcome != nil {
		a.Status = stateName(st.outcome.State)
	} else if d := s.drains[e.Queue]; d != nil {
		a.Note = d.noteOf(key)
	}
	return a, nil
}

// setClock follows the chain, so that a dead request is refused before it is
// acknowledged.
func (s *server) setClock(c clock) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.height > s.seen.height {
		s.seen = c
	}
}

func (s *server) clock() clock {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.seen
}

// submit takes an encoded entry.Request. The answer has a receipt only when
// the request is on the disk.
func (s *server) submit(w http.ResponseWriter, r *http.Request) {
	began := time.Now()
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, int64(s.rules.MaxBytes)))
	if err != nil {
		refuse(w, http.StatusRequestEntityTooLarge, err)
		return
	}
	q, err := s.rules.Check(raw)
	if err != nil {
		refuse(w, http.StatusUnprocessableEntity, err)
		return
	}
	// A retry gets its receipt whatever became of the request.
	if _, err := s.store.find(q.Key()); errors.Is(err, errMissing) {
		if code, err := s.check(r.Context(), q); err != nil {
			if code != http.StatusUnprocessableEntity {
				w.Header().Set("Retry-After", "5")
			}
			refuse(w, code, err)
			return
		}
	} else if err != nil {
		internal(w, err)
		return
	}
	_, existing, err := s.store.admit(raw, q, s.limits)
	var full errFull
	var late errPromise
	switch {
	case errors.Is(err, errConflict):
		refuse(w, http.StatusConflict, err)
		return
	case errors.As(err, &full):
		w.Header().Set("Retry-After", "5")
		refuse(w, http.StatusTooManyRequests, err)
		return
	case errors.As(err, &late):
		w.Header().Set("Retry-After", "5")
		refuse(w, http.StatusServiceUnavailable, err)
		return
	case err != nil:
		internal(w, err)
		return
	}
	a, err := s.answer(q.Key())
	if err != nil {
		internal(w, err)
		return
	}
	code := http.StatusOK
	if !existing {
		code = http.StatusAccepted
		s.received.add(time.Since(began))
	}
	reply(w, code, a)
}

// check refuses what would only take the room of others. It comes before the
// receipt, because after it the gateway owes the client an attempt.
func (s *server) check(ctx context.Context, q entry.Signed) (code int, err error) {
	if err := s.store.room(q, s.limits); err != nil {
		return http.StatusTooManyRequests, err
	}
	now := s.clock()
	if now.height == 0 {
		// It has just started, and a promise needs the height.
		if now, err = s.node.head(ctx); err == nil {
			s.setClock(now)
		}
	}
	if now.height > 0 {
		if now.passed(q.Deadline) {
			return http.StatusUnprocessableEntity, errors.New("the deadline has passed")
		}
		d := q.Deadline
		near := d.Height > 0 && d.Height-now.height <= s.blocks || d.UnixTime > 0 && d.UnixTime-now.unix <= int64(s.ahead/time.Second)
		if !near {
			return http.StatusUnprocessableEntity, fmt.Errorf("the deadline is more than %d blocks and %s away", s.blocks, s.ahead)
		}
	}
	// The queue may have brought it here from another gateway before.
	if o, err := s.store.outcome(q.SignedDigest); err != nil || o != nil {
		if err != nil {
			log.Print(err)
			return http.StatusServiceUnavailable, errors.New("the gateway cannot answer now")
		}
		return 0, nil
	}
	err = s.checker.Check(ctx, q)
	switch {
	case errors.As(err, new(admission.Refused)):
		return http.StatusUnprocessableEntity, err
	case errors.Is(err, admission.ErrBusy):
		return http.StatusServiceUnavailable, err
	case err != nil:
		return http.StatusUnprocessableEntity, err
	}
	return 0, nil
}

func (s *server) status(w http.ResponseWriter, r *http.Request) {
	a, err := s.answer(r.PathValue("signer") + "/" + r.PathValue("kind") + "/" + r.PathValue("id"))
	switch {
	case errors.Is(err, errMissing):
		refuse(w, http.StatusNotFound, err)
	case err != nil:
		internal(w, err)
	default:
		reply(w, http.StatusOK, a)
	}
}

func (s *server) order(w http.ResponseWriter, r *http.Request) {
	o, err := s.node.market.Order(r.Context(), &market.QueryOrderRequest{Id: r.PathValue("id")})
	s.pass(w, o, err)
}

func (s *server) market(w http.ResponseWriter, r *http.Request) {
	out := map[string]json.RawMessage{}
	for name, ask := range map[string]func() (proto.Message, error){
		"market": func() (proto.Message, error) {
			return s.node.market.Market(r.Context(), &market.QueryMarketRequest{Id: s.rules.Market})
		},
		"fee": func() (proto.Message, error) {
			return s.node.market.Fee(r.Context(), &market.QueryFeeRequest{Market: s.rules.Market})
		},
		// The next batch, as a matcher signs for it.
		"preview": func() (proto.Message, error) {
			return s.node.market.Preview(r.Context(), &market.QueryPreviewRequest{Market: s.rules.Market})
		},
	} {
		m, err := ask()
		if err == nil {
			out[name], err = codec.ProtoMarshalJSON(m, nil)
		}
		if err != nil {
			s.pass(w, nil, err)
			return
		}
	}
	reply(w, http.StatusOK, out)
}

// pass hands on an answer of the node, which is not signed.
func (s *server) pass(w http.ResponseWriter, m proto.Message, err error) {
	if missing(err) {
		refuse(w, http.StatusNotFound, errMissing)
		return
	}
	if err != nil {
		internal(w, err)
		return
	}
	j, err := codec.ProtoMarshalJSON(m, nil)
	if err != nil {
		internal(w, err)
		return
	}
	reply(w, http.StatusOK, json.RawMessage(j))
}

// report is the load of one queue.
type report struct {
	Queue string `json:"queue"`
	// Depth counts the unresolved requests, and Limit is how many there can
	// be.
	Depth int `json:"depth"`
	Limit int `json:"limit"`
	// Aside counts those that the chain does not take for now. They do not
	// count in Depth.
	Aside int `json:"aside"`
	// OldestSeconds is the age of the first unresolved request.
	OldestSeconds int64  `json:"oldest_seconds"`
	Paused        bool   `json:"paused"`
	Position      string `json:"position"`
}

func (s *server) queues(w http.ResponseWriter, _ *http.Request) {
	out := struct {
		Queues      []report           `json:"queues"`
		SignerLimit int                `json:"signer_limit"`
		Height      int64              `json:"height,string"`
		ReceiptMs   map[string]float64 `json:"receipt_ms"`
		CommitMs    map[string]float64 `json:"commit_ms"`
	}{SignerLimit: s.limits.signer, Height: s.clock().height, ReceiptMs: s.received.quantiles(), CommitMs: s.store.committed.quantiles()}
	for _, q := range queues {
		first, err := s.store.oldest(q)
		if err != nil {
			internal(w, err)
			return
		}
		paused, err := s.store.mark(q, markPaused)
		if err != nil {
			internal(w, err)
			return
		}
		position, err := s.store.mark(q, markPosition)
		if err != nil {
			internal(w, err)
			return
		}
		r := report{Queue: queueNames[q], Depth: s.store.depth(q), Limit: s.limits.backlog[q], Aside: s.store.asides(q), Paused: paused != 0, Position: strconv.FormatUint(position, 10)}
		if first != nil {
			r.OldestSeconds = (s.store.stamp() - first.Entry.UnixMs) / 1000
		}
		out.Queues = append(out.Queues, r)
	}
	reply(w, http.StatusOK, out)
}

func number(r *http.Request, name string, otherwise uint64) (uint64, error) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return otherwise, nil
	}
	n, err := strconv.ParseUint(v, 10, 63)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", name, err)
	}
	return n, nil
}

const maxPage = 1000

// log publishes the hash chain of a queue, for anyone who wants to keep the
// gateway honest.
func (s *server) log(w http.ResponseWriter, r *http.Request) {
	q, err := queueNamed(r.PathValue("queue"))
	if err != nil {
		refuse(w, http.StatusNotFound, err)
		return
	}
	after, err := number(r, "after", 0)
	limit, bad := number(r, "limit", maxPage)
	if err = errors.Join(err, bad); err != nil {
		refuse(w, http.StatusBadRequest, err)
		return
	}
	// The entries are read first, so that the head covers them.
	records, err := s.store.records(q, after, int(min(limit, maxPage)))
	if err != nil {
		internal(w, err)
		return
	}
	head, err := s.store.head(q)
	if err != nil {
		internal(w, err)
		return
	}
	out := struct {
		Head    encoded   `json:"head"`
		Entries []encoded `json:"entries"`
	}{Entries: []encoded{}}
	if out.Head, err = encode(&head); err != nil {
		internal(w, err)
		return
	}
	for _, rec := range records {
		e, err := encode(&rec.Entry)
		if err != nil {
			internal(w, err)
			return
		}
		out.Entries = append(out.Entries, e)
	}
	reply(w, http.StatusOK, out)
}

// stream follows the committed topic from a cursor, one JSON object a line.
// Every line has the cursor to go on from. A gap says that older entries are
// no longer on the chain, and where they are.
func (s *server) stream(w http.ResponseWriter, r *http.Request) {
	after, err := number(r, "after", 0)
	if err != nil {
		refuse(w, http.StatusBadRequest, err)
		return
	}
	flush, ok := w.(http.Flusher)
	if !ok {
		internal(w, errors.New("the connection cannot stream"))
		return
	}
	// The server's write timeout is for whole answers.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	flush.Flush()
	lines := json.NewEncoder(w)
	for {
		res, err := s.node.topics.Entries(r.Context(), &topics.QueryEntriesRequest{Topic: s.topic, After: after, Limit: 100})
		if err != nil {
			if r.Context().Err() == nil {
				log.Printf("stream: %v", err)
				_ = lines.Encode(map[string]string{"error": "the gateway cannot read the topic now", "after": strconv.FormatUint(after, 10)})
			}
			return
		}
		if res.Gap {
			if lines.Encode(map[string]any{"gap": true, "archive": res.Archive, "after": strconv.FormatUint(after, 10)}) != nil {
				return
			}
			after = max(after, res.FirstAvailable, 1) - 1
		}
		for _, e := range res.Entries {
			j, err := codec.ProtoMarshalJSON(&e, nil)
			if err != nil {
				log.Printf("stream: %v", err)
				return
			}
			after = e.Sequence
			if lines.Encode(map[string]any{"entry": json.RawMessage(j), "after": strconv.FormatUint(after, 10)}) != nil {
				return
			}
		}
		if len(res.Entries) > 0 {
			flush.Flush()
			continue
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(s.poll):
		}
	}
}

// samples keeps the last durations.
type samples struct {
	mu   sync.Mutex
	last []float64
	next int
}

func (s *samples) add(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ms := float64(d.Microseconds()) / 1000
	if len(s.last) < 1000 {
		s.last = append(s.last, ms)
		return
	}
	s.last[s.next] = ms
	s.next = (s.next + 1) % len(s.last)
}

func (s *samples) quantiles() map[string]float64 {
	s.mu.Lock()
	sorted := slices.Clone(s.last)
	s.mu.Unlock()
	if len(sorted) == 0 {
		return nil
	}
	slices.Sort(sorted)
	at := func(p float64) float64 { return sorted[int(p*float64(len(sorted)-1))] }
	return map[string]float64{"p50": at(0.5), "p95": at(0.95), "max": at(1)}
}
