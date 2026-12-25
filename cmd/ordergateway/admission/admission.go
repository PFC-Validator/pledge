// Package admission asks a node about a signed request before anyone promises
// to bring it to the chain. A key costs nothing, so a request that the chain
// would refuse anyway must not take the room of others.
package admission

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/cosmos/cosmos-sdk/types"
	txtypes "github.com/cosmos/cosmos-sdk/types/tx"
	"github.com/cosmos/cosmos-sdk/types/tx/signing"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/terra-money/core/v2/cmd/ordergateway/entry"
	agents "github.com/terra-money/core/v2/x/agents/types"
	intents "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// Trial is what the chain would make of a transaction now.
type Trial struct {
	Gas       uint64
	Responses []*codectypes.Any
	// Refused is the chain's reason, and Message the index of the message
	// that failed, or -1 when the transaction itself did.
	Refused string
	Message int
}

var failedMessage = regexp.MustCompile(`^failed to execute message; message index: (\d+)`)

// MessageOf returns the index of the message that a transaction's log blames,
// or -1. A failure without one is the fault of who made the transaction.
func MessageOf(log string) int {
	if m := failedMessage.FindStringSubmatch(log); m != nil {
		if i, err := strconv.Atoi(m[1]); err == nil {
			return i
		}
	}
	return -1
}

// Bare is a failure's log without the part that names the message.
func Bare(log string) string {
	if at := failedMessage.FindStringIndex(log); at != nil {
		log = strings.TrimPrefix(log[at[1]:], ": ")
	}
	return log
}

// Try simulates a transaction. An error means that the node could not say.
func Try(ctx context.Context, txs txtypes.ServiceClient, tx []byte) (Trial, error) {
	res, err := txs.Simulate(ctx, &txtypes.SimulateRequest{TxBytes: tx})
	if err != nil {
		// The node's own refusal has no better code than this.
		if s, ok := status.FromError(err); ok && s.Code() == codes.Unknown {
			return Trial{Refused: s.Message(), Message: MessageOf(s.Message())}, nil
		}
		return Trial{}, err
	}
	if res.GasInfo == nil || res.Result == nil {
		return Trial{}, errors.New("the node gave no result")
	}
	return Trial{Gas: res.GasInfo.GasUsed, Responses: res.Result.MsgResponses, Message: -1}, nil
}

// Refused is a request that the chain would not take.
type Refused struct{ why string }

func (r Refused) Error() string { return r.why }

func refuse(format string, args ...any) error { return Refused{fmt.Sprintf(format, args...)} }

// ErrBusy means that nothing is known of the signer and the node cannot say.
var ErrBusy = errors.New("the node cannot vouch for the signer now, try again")

const (
	// Ahead is how far a cancel's sequence can be ahead of its account.
	Ahead = 16
	// patience is how long a client waits for the node at most.
	patience = time.Second
	// most is how many accounts are remembered.
	most = 100_000
)

// Checker asks a node. Signers that brought something to the chain before do
// not wait behind those that it knows nothing about, and are taken while the
// node is away.
type Checker struct {
	accounts authtypes.QueryClient
	txs      txtypes.ServiceClient
	// matchers are the venue's own. Their keys need no account.
	matchers []string

	friends, strangers chan struct{}

	mu    sync.Mutex
	known map[string]bool
}

// New returns a checker that uses a connection to a node.
func New(conn grpc.ClientConnInterface, matchers []string) *Checker {
	return &Checker{
		accounts: authtypes.NewQueryClient(conn), txs: txtypes.NewServiceClient(conn), matchers: matchers,
		friends: make(chan struct{}, 32), strangers: make(chan struct{}, 16), known: map[string]bool{},
	}
}

// Know remembers that a signer has an account.
func (c *Checker) Know(signer string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.known) >= most {
		clear(c.known)
	}
	c.known[signer] = true
}

func (c *Checker) knows(signer string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.known[signer]
}

// Check returns a Refused when the chain would refuse the request as it is now,
// and ErrBusy when it cannot tell for a stranger. Of a settlement only the
// signer is checked, because its time may yet come.
func (c *Checker) Check(ctx context.Context, q entry.Signed) error {
	if q.Kind == entry.KindSettle && slices.Contains(c.matchers, q.Signer) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, patience)
	defer cancel()
	unknown, slots := ErrBusy, c.strangers
	if c.knows(q.Signer) {
		unknown, slots = nil, c.friends
	}
	select {
	case slots <- struct{}{}:
		defer func() { <-slots }()
	case <-ctx.Done():
		return unknown
	}
	// A delegate can do without an account. The principal, whose funds they
	// are, cannot.
	payer := q.Signer
	if q.Kind == entry.KindPlace {
		payer = q.Request.Place.Doc.Principal
	}
	res, err := c.accounts.AccountInfo(ctx, &authtypes.QueryAccountInfoRequest{Address: payer})
	if s := status.Convert(err); err != nil && (s.Code() == codes.NotFound || strings.Contains(s.Message(), "not found")) {
		return refuse("%s has no account on the chain", payer)
	}
	if err != nil || res.Info == nil {
		return unknown
	}
	if q.Kind == entry.KindCancel {
		switch {
		case q.Request.Cancel.AccountNumber != res.Info.AccountNumber:
			return refuse("the account number of %s is %d", q.Signer, res.Info.AccountNumber)
		case q.Sequence < res.Info.Sequence:
			return refuse("the account's sequence is %d and the cancel is signed for %d", res.Info.Sequence, q.Sequence)
		case q.Sequence >= res.Info.Sequence+Ahead:
			return refuse("the account's sequence is %d, and a cancel for %d is too far ahead", res.Info.Sequence, q.Sequence)
		}
	}
	if q.Kind == entry.KindSettle {
		return nil
	}
	sequence := res.Info.Sequence
	for range 3 {
		tx, err := rehearsal(q, payer, sequence)
		if err != nil {
			return refuse("%v", err)
		}
		trial, err := Try(ctx, c.txs, tx)
		if err != nil {
			return unknown
		}
		if trial.Refused == "" {
			c.Know(q.Signer)
			return nil
		}
		// Another transaction of the account is on its way, and the node
		// counts it already.
		m := expects.FindStringSubmatch(trial.Refused)
		if m == nil {
			return refuse("the chain would refuse it now: %.300s", trial.Refused)
		}
		if sequence, err = strconv.ParseUint(m[1], 10, 64); err != nil {
			return unknown
		}
	}
	return unknown
}

var expects = regexp.MustCompile(`^account sequence mismatch, expected (\d+),`)

// rehearsal is a transaction in which the owner of the funds brings the request
// alone. A simulation checks no signature on the transaction, only that of the
// request.
func rehearsal(q entry.Signed, payer string, sequence uint64) ([]byte, error) {
	var body, public []byte
	fee := &txtypes.Fee{}
	switch q.Kind {
	case entry.KindPlace:
		p := q.Request.Place
		var m sdk.Msg = &intents.MsgSubmitIntent{Submitter: payer, Doc: p.Doc, PublicKey: p.PublicKey, Signature: p.Signature}
		if p.MandateId != "" {
			m = &agents.MsgSubmitDelegated{Submitter: payer, MandateId: p.MandateId, Doc: p.Doc, PublicKey: p.PublicKey, Signature: p.Signature}
		}
		any, err := codectypes.NewAnyWithValue(m)
		if err != nil {
			return nil, err
		}
		if body, err = (&txtypes.TxBody{Messages: []*codectypes.Any{any}}).Marshal(); err != nil {
			return nil, err
		}
		public = p.PublicKey
	case entry.KindCancel:
		var raw txtypes.TxRaw
		var auth txtypes.AuthInfo
		if err := errors.Join(pledgeway.DecodeCanonical(q.Request.Cancel.Tx, &raw), entry.Codec.Unmarshal(raw.AuthInfoBytes, &auth)); err != nil {
			return nil, err
		}
		// The fee stays, so that an account which cannot pay it is found.
		body, fee = raw.BodyBytes, auth.Fee
		public = auth.SignerInfos[0].PublicKey.GetCachedValue().(*secp256k1.PubKey).Key
	default:
		return nil, fmt.Errorf("a %s cannot be tried alone", q.Kind)
	}
	key, err := codectypes.NewAnyWithValue(&secp256k1.PubKey{Key: public})
	if err != nil {
		return nil, err
	}
	auth, err := (&txtypes.AuthInfo{Fee: fee, SignerInfos: []*txtypes.SignerInfo{{
		PublicKey: key, Sequence: sequence,
		ModeInfo: &txtypes.ModeInfo{Sum: &txtypes.ModeInfo_Single_{Single: &txtypes.ModeInfo_Single{Mode: signing.SignMode_SIGN_MODE_DIRECT}}},
	}}}).Marshal()
	if err != nil {
		return nil, err
	}
	return (&txtypes.TxRaw{BodyBytes: body, AuthInfoBytes: auth, Signatures: [][]byte{make([]byte, 64)}}).Marshal()
}
