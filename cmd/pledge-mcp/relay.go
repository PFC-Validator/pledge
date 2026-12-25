package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	errorsmod "cosmossdk.io/errors"
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	cryptocodec "github.com/cosmos/cosmos-sdk/crypto/codec"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	txtypes "github.com/cosmos/cosmos-sdk/types/tx"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/cosmos/gogoproto/proto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/status"

	agents "github.com/terra-money/core/v2/x/agents/types"
	intents "github.com/terra-money/core/v2/x/intents/types"
	topics "github.com/terra-money/core/v2/x/topics/types"
)

// cdc knows the messages that this program reads and relays.
var cdc = func() *codec.ProtoCodec {
	registry := codectypes.NewInterfaceRegistry()
	cryptocodec.RegisterInterfaces(registry)
	intents.RegisterInterfaces(registry)
	agents.RegisterInterfaces(registry)
	topics.RegisterInterfaces(registry)
	return codec.NewProtoCodec(registry)
}()

// dial connects to a node with the SDK's encoding. gRPC's default panics on a
// message with a math.Int of its own.
func dial(target string, options ...grpc.DialOption) (*grpc.ClientConn, error) {
	return grpc.NewClient(target, append(options, grpc.WithDefaultCallOptions(grpc.ForceCodec(cdc.GRPCCodec())))...)
}

// relay reads a node and passes signed transactions to it.
type relay struct {
	chainID  string
	cdc      *codec.ProtoCodec
	intents  intents.QueryClient
	agents   agents.QueryClient
	topics   topics.QueryClient
	accounts authtypes.QueryClient
	txs      txtypes.ServiceClient
}

func newRelay(conn grpc.ClientConnInterface, chainID string) *relay {
	return &relay{
		chainID: chainID, cdc: cdc,
		intents: intents.NewQueryClient(conn), agents: agents.NewQueryClient(conn), topics: topics.NewQueryClient(conn),
		accounts: authtypes.NewQueryClient(conn), txs: txtypes.NewServiceClient(conn),
	}
}

// chainError is a refusal by the chain, with the code a native client sees.
type chainError struct {
	Codespace string `json:"codespace"`
	Code      uint32 `json:"code"`
	Message   string `json:"message"`
	TxHash    string `json:"tx_hash,omitempty"`
}

func (e *chainError) Error() string {
	return fmt.Sprintf("%s/%d: %s", e.Codespace, e.Code, e.Message)
}

// queryError keeps the status of a refused query.
func queryError(err error) error {
	if s, ok := status.FromError(err); ok {
		return &chainError{Codespace: "grpc", Code: uint32(s.Code()), Message: s.Message()}
	}
	return err
}

// signedTx is a transaction from the client's wallet: the two encodings that
// prepare_transaction returned and a signature for each signer.
type signedTx struct {
	BodyBytes     []byte   `json:"body_bytes"`
	AuthInfoBytes []byte   `json:"auth_info_bytes"`
	Signatures    [][]byte `json:"signatures"`
}

// messages decodes the transaction and checks its form.
func (r *relay) messages(tx signedTx) ([]sdk.Msg, error) {
	var body txtypes.TxBody
	if err := r.cdc.Unmarshal(tx.BodyBytes, &body); err != nil {
		return nil, fmt.Errorf("body_bytes: %w", err)
	}
	var auth txtypes.AuthInfo
	if err := r.cdc.Unmarshal(tx.AuthInfoBytes, &auth); err != nil {
		return nil, fmt.Errorf("auth_info_bytes: %w", err)
	}
	if len(tx.Signatures) == 0 || len(tx.Signatures) != len(auth.SignerInfos) {
		return nil, fmt.Errorf("%d signatures for %d signers", len(tx.Signatures), len(auth.SignerInfos))
	}
	msgs := make([]sdk.Msg, len(body.Messages))
	for i, m := range body.Messages {
		msg, ok := m.GetCachedValue().(sdk.Msg)
		if !ok {
			return nil, fmt.Errorf("message %d is not one this server relays", i)
		}
		msgs[i] = msg
	}
	return msgs, nil
}

// relayed is what is known once a node has taken a transaction.
type relayed struct {
	TxHash string `json:"tx_hash"`
	// AlreadyKnown means the node had this same transaction before.
	AlreadyKnown bool `json:"already_known"`
}

// broadcast passes the transaction on. The hash is known before the node
// answers, so that a lost reply can be followed up.
func (r *relay) broadcast(ctx context.Context, tx signedTx) (relayed, error) {
	raw, err := (&txtypes.TxRaw{BodyBytes: tx.BodyBytes, AuthInfoBytes: tx.AuthInfoBytes, Signatures: tx.Signatures}).Marshal()
	if err != nil {
		return relayed{}, err
	}
	out := relayed{TxHash: fmt.Sprintf("%X", sha256.Sum256(raw))}
	res, err := r.txs.BroadcastTx(ctx, &txtypes.BroadcastTxRequest{TxBytes: raw, Mode: txtypes.BroadcastMode_BROADCAST_MODE_SYNC})
	if err != nil {
		return out, fmt.Errorf("transaction %s may or may not have been accepted, look for it with get_result: %w", out.TxHash, err)
	}
	t := res.TxResponse
	switch {
	case t == nil:
		return out, fmt.Errorf("transaction %s may or may not have been accepted, look for it with get_result", out.TxHash)
	case is(t, sdkerrors.ErrTxInMempoolCache):
		out.AlreadyKnown = true
	case t.Code != 0:
		return out, &chainError{Codespace: t.Codespace, Code: t.Code, Message: t.RawLog, TxHash: out.TxHash}
	}
	return out, nil
}

func is(t *sdk.TxResponse, err *errorsmod.Error) bool {
	return t.Codespace == err.Codespace() && t.Code == err.ABCICode()
}

// json encodes a protobuf message as the node's own API does.
func (r *relay) json(m proto.Message, err error) (any, error) {
	if err != nil {
		return nil, queryError(err)
	}
	b, err := codec.ProtoMarshalJSON(m, nil)
	return json.RawMessage(b), err
}

// decode reads a tool's arguments and refuses unknown ones.
func decode(arguments json.RawMessage, into any) error {
	d := json.NewDecoder(bytes.NewReader(arguments))
	d.DisallowUnknownFields()
	if err := d.Decode(into); err != nil {
		return errors.New("arguments: " + strings.TrimPrefix(err.Error(), "json: "))
	}
	return nil
}
