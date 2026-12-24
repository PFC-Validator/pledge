package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/topics/types"
)

// Request headers. A caller proves its account by signing requestBytes.
const (
	headerKey       = "X-Pledge-Key"       // base64 secp256k1 public key
	headerTime      = "X-Pledge-Time"      // Unix seconds
	headerSignature = "X-Pledge-Signature" // base64, 64 bytes

	requestDomain = "pledge.topics.v1.PayloadRequest"
	// maxSkew bounds how long a captured request could be sent again.
	maxSkew = time.Minute
)

// topicPolicy reads a topic from committed state. It is asked on every
// request, so a revoked account is refused from the next block on.
type topicPolicy interface {
	Topic(ctx context.Context, id string) (types.Topic, error)
}

// chainPolicy asks a node.
type chainPolicy struct{ client types.QueryClient }

func (p chainPolicy) Topic(ctx context.Context, id string) (types.Topic, error) {
	res, err := p.client.Topic(ctx, &types.QueryTopicRequest{Id: id})
	if err != nil {
		return types.Topic{}, err
	}
	return res.Topic, nil
}

type server struct {
	chainID  string
	policy   topicPolicy
	store    *store
	maxBytes int64
	now      func() time.Time
}

type payloadBody struct {
	Commitment string `json:"commitment,omitempty"`
	Salt       []byte `json:"salt"`
	Payload    []byte `json:"payload"`
}

// gapBody answers for a payload that retention has removed.
type gapBody struct {
	Gap        bool   `json:"gap"`
	Commitment string `json:"commitment"`
	StoredAt   int64  `json:"stored_at"`
	Archive    string `json:"archive,omitempty"`
}

func (s *server) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/topics/{namespace}/{name}/payloads", s.upload)
	mux.HandleFunc("GET /v1/topics/{namespace}/{name}/payloads/{commitment}", s.download)
	return mux
}

// requestBytes is what a caller signs.
func requestBytes(chainID, method, path, unixTime string, body []byte) []byte {
	return fmt.Appendf(nil, "%s\x00%s\n%s\n%s\n%s\n%s", requestDomain, chainID, method, path, unixTime, pledgeway.HashHex(body))
}

func (s *server) caller(r *http.Request, body []byte) (string, bool) {
	key, err := base64.StdEncoding.DecodeString(r.Header.Get(headerKey))
	if err != nil {
		return "", false
	}
	signature, err := base64.StdEncoding.DecodeString(r.Header.Get(headerSignature))
	if err != nil {
		return "", false
	}
	at := r.Header.Get(headerTime)
	unix, err := strconv.ParseInt(at, 10, 64)
	if err != nil || s.now().Sub(time.Unix(unix, 0)).Abs() > maxSkew {
		return "", false
	}
	if !pledgeway.VerifySecp256k1(key, requestBytes(s.chainID, r.Method, r.URL.Path, at, body), signature) {
		return "", false
	}
	return sdk.AccAddress((&secp256k1.PubKey{Key: key}).Address()).String(), true
}

// admit answers the request itself when it returns false. An unknown topic
// looks like a forbidden one, and without an answer from the chain nobody is
// let in.
func (s *server) admit(w http.ResponseWriter, r *http.Request, body []byte, may func(types.Topic, string) bool) (types.Topic, bool) {
	account, ok := s.caller(r, body)
	if !ok {
		fail(w, http.StatusUnauthorized, "the request is not signed, or not for this time and chain")
		return types.Topic{}, false
	}
	t, err := s.policy.Topic(r.Context(), r.PathValue("namespace")+"/"+r.PathValue("name"))
	if code := status.Code(err); err != nil && code != codes.NotFound && code != codes.InvalidArgument {
		log.Printf("read topic policy: %v", err)
		fail(w, http.StatusServiceUnavailable, "the topic's rules cannot be read")
		return t, false
	}
	if err != nil || !may(t, account) {
		fail(w, http.StatusForbidden, "not allowed")
		return t, false
	}
	return t, true
}

// upload takes a publisher's payload before it publishes the commitment.
func (s *server) upload(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.maxBytes))
	if err != nil {
		fail(w, http.StatusRequestEntityTooLarge, "the request is too large or was cut off")
		return
	}
	t, ok := s.admit(w, r, body, types.Topic.CanPublish)
	if !ok {
		return
	}
	if t.Visibility != types.Visibility_VISIBILITY_RESTRICTED {
		fail(w, http.StatusConflict, "the topic is public: its payloads go on the chain")
		return
	}
	var in payloadBody
	if err := json.Unmarshal(body, &in); err != nil || len(in.Salt) != saltSize {
		fail(w, http.StatusBadRequest, "send salt, 32 bytes, and payload, both in base64")
		return
	}
	commitment, err := s.store.put(t.Id, in.Salt, in.Payload)
	switch {
	case errors.Is(err, errExpired):
		s.gap(w, t, commitment)
	case err != nil:
		internal(w, err)
	default:
		reply(w, http.StatusCreated, map[string]string{"commitment": commitment})
	}
}

func (s *server) download(w http.ResponseWriter, r *http.Request) {
	t, ok := s.admit(w, r, nil, types.Topic.CanRead)
	if !ok {
		return
	}
	commitment := r.PathValue("commitment")
	if !validCommitment(commitment) {
		fail(w, http.StatusBadRequest, "the commitment must be 64 lower-case hex digits")
		return
	}
	salt, payload, _, err := s.store.get(t.Id, commitment)
	switch {
	case errors.Is(err, errNotStored):
		fail(w, http.StatusNotFound, err.Error())
	case errors.Is(err, errExpired):
		s.gap(w, t, commitment)
	case err != nil:
		internal(w, err)
	default:
		reply(w, http.StatusOK, payloadBody{Commitment: commitment, Salt: salt, Payload: payload})
	}
}

func (s *server) gap(w http.ResponseWriter, t types.Topic, commitment string) {
	_, _, r, err := s.store.get(t.Id, commitment)
	if !errors.Is(err, errExpired) {
		internal(w, fmt.Errorf("expired payload changed: %w", err))
		return
	}
	reply(w, http.StatusGone, gapBody{Gap: true, Commitment: commitment, StoredAt: r.StoredAt, Archive: t.Archive})
}

func reply(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("send answer: %v", err)
	}
}

func fail(w http.ResponseWriter, code int, message string) {
	reply(w, code, map[string]string{"error": message})
}

func internal(w http.ResponseWriter, err error) {
	log.Printf("payload store: %v", err)
	fail(w, http.StatusInternalServerError, "the payload store failed")
}
