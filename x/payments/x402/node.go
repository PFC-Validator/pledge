package x402

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"sync"

	errorsmod "cosmossdk.io/errors"
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	cryptocodec "github.com/cosmos/cosmos-sdk/crypto/codec"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	txtypes "github.com/cosmos/cosmos-sdk/types/tx"
	"github.com/cosmos/cosmos-sdk/types/tx/signing"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/encoding"
	"google.golang.org/grpc/status"

	intents "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/payments/types"
)

// Node reads one node of the chain and sends it transactions.
type Node struct {
	ChainID string
	// Key pays for transactions. A node that is only read needs none.
	Key *secp256k1.PrivKey
	// Fee and Gas are those of one settlement.
	Fee sdk.Coins
	Gas uint64

	payments types.QueryClient
	intents  intents.QueryClient
	accounts authtypes.QueryClient
	txs      txtypes.ServiceClient
	// sending keeps two transactions from taking the same sequence.
	sending sync.Mutex
}

var cdc = func() *codec.ProtoCodec {
	registry := codectypes.NewInterfaceRegistry()
	cryptocodec.RegisterInterfaces(registry)
	types.RegisterInterfaces(registry)
	return codec.NewProtoCodec(registry)
}()

// Codec is the encoding of a connection to a node. The one that gRPC uses by
// default cannot decode the SDK's integers.
func Codec() encoding.Codec { return cdc.GRPCCodec() }

// NewNode returns a node behind a gRPC connection that uses Codec.
func NewNode(conn grpc.ClientConnInterface, chainID string) *Node {
	return &Node{
		ChainID: chainID, payments: types.NewQueryClient(conn), intents: intents.NewQueryClient(conn),
		accounts: authtypes.NewQueryClient(conn), txs: txtypes.NewServiceClient(conn),
	}
}

// Payment returns the committed receipt of a charge, or nil while there is
// none.
func (n *Node) Payment(ctx context.Context, payee, chargeID string) (*types.Payment, error) {
	res, err := n.payments.Payment(ctx, &types.QueryPaymentRequest{Payee: payee, ChargeId: chargeID})
	if err != nil {
		return nil, err
	}
	if res.Status != types.PaymentStatus_PAYMENT_STATUS_SETTLED {
		return nil, nil
	}
	return res.Payment, nil
}

// Verify asks whether a settlement would succeed now.
func (n *Node) Verify(ctx context.Context, msg types.MsgSettlePayment) (*types.QueryVerifyPaymentResponse, error) {
	return n.payments.VerifyPayment(ctx, &types.QueryVerifyPaymentRequest{Settlement: msg})
}

// OfferKey returns the key a payee registered, or nil.
func (n *Node) OfferKey(ctx context.Context, payee string) ([]byte, error) {
	res, err := n.payments.OfferKey(ctx, &types.QueryOfferKeyRequest{Payee: payee})
	if status.Code(err) == codes.NotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return res.OfferKey.PublicKey, nil
}

// IntentType returns a registered type.
func (n *Node) IntentType(ctx context.Context, name string, version uint32) (intents.IntentType, error) {
	res, err := n.intents.Type(ctx, &intents.QueryTypeRequest{Name: name, Version: version})
	if err != nil {
		return intents.IntentType{}, err
	}
	return res.Type, nil
}

// Address is the account that sends.
func (n *Node) Address() string { return sdk.AccAddress(n.Key.PubKey().Address()).String() }

// errUnknownOutcome means that a transaction may have reached the chain.
var errUnknownOutcome = errors.New("the transaction may or may not have been accepted")

// Send signs and broadcasts a settlement. It does not wait for a block. The
// hash is returned with errUnknownOutcome too, so that it can be looked for.
func (n *Node) Send(ctx context.Context, msg types.MsgSettlePayment) (string, error) {
	n.sending.Lock()
	defer n.sending.Unlock()
	msg.Submitter = n.Address()
	account, err := n.accounts.AccountInfo(ctx, &authtypes.QueryAccountInfoRequest{Address: msg.Submitter})
	if err != nil {
		return "", err
	}
	raw, err := n.sign(&msg, account.Info)
	if err != nil {
		return "", err
	}
	hash := fmt.Sprintf("%X", sha256.Sum256(raw))
	res, err := n.txs.BroadcastTx(ctx, &txtypes.BroadcastTxRequest{TxBytes: raw, Mode: txtypes.BroadcastMode_BROADCAST_MODE_SYNC})
	if err != nil {
		return hash, fmt.Errorf("%w: %w", errUnknownOutcome, err)
	}
	t := res.TxResponse
	if t == nil {
		return hash, errUnknownOutcome
	}
	if t.Code != 0 && !isError(t, sdkerrors.ErrTxInMempoolCache) {
		return "", txError(t)
	}
	return hash, nil
}

func (n *Node) sign(msg sdk.Msg, account *authtypes.BaseAccount) ([]byte, error) {
	if account == nil {
		return nil, errors.New("the node knows no such account")
	}
	message, err := codectypes.NewAnyWithValue(msg)
	if err != nil {
		return nil, err
	}
	key, err := codectypes.NewAnyWithValue(n.Key.PubKey())
	if err != nil {
		return nil, err
	}
	body, err := cdc.Marshal(&txtypes.TxBody{Messages: []*codectypes.Any{message}})
	if err != nil {
		return nil, err
	}
	auth, err := cdc.Marshal(&txtypes.AuthInfo{
		SignerInfos: []*txtypes.SignerInfo{{
			PublicKey: key, Sequence: account.Sequence,
			ModeInfo: &txtypes.ModeInfo{Sum: &txtypes.ModeInfo_Single_{Single: &txtypes.ModeInfo_Single{Mode: signing.SignMode_SIGN_MODE_DIRECT}}},
		}},
		Fee: &txtypes.Fee{Amount: n.Fee, GasLimit: n.Gas},
	})
	if err != nil {
		return nil, err
	}
	doc, err := (&txtypes.SignDoc{BodyBytes: body, AuthInfoBytes: auth, ChainId: n.ChainID, AccountNumber: account.AccountNumber}).Marshal()
	if err != nil {
		return nil, err
	}
	signature, err := n.Key.Sign(doc)
	if err != nil {
		return nil, err
	}
	return (&txtypes.TxRaw{BodyBytes: body, AuthInfoBytes: auth, Signatures: [][]byte{signature}}).Marshal()
}

// Result returns the outcome of a transaction: done is false until it is in a
// block, and err is set when it failed there.
func (n *Node) Result(ctx context.Context, hash string) (done bool, err error) {
	res, err := n.txs.GetTx(ctx, &txtypes.GetTxRequest{Hash: hash})
	if err != nil || res.TxResponse == nil {
		// A node that does not find it or cannot answer has told nothing.
		return false, nil
	}
	if res.TxResponse.Code != 0 {
		return true, txError(res.TxResponse)
	}
	return true, nil
}

func isError(t *sdk.TxResponse, err *errorsmod.Error) bool {
	return t.Codespace == err.Codespace() && t.Code == err.ABCICode()
}

func txError(t *sdk.TxResponse) error {
	return errorsmod.ABCIError(t.Codespace, t.Code, t.RawLog)
}
