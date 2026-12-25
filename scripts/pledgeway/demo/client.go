package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/client"
	clienttx "github.com/cosmos/cosmos-sdk/client/tx"
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/crypto/keyring"
	"github.com/cosmos/cosmos-sdk/std"
	sdk "github.com/cosmos/cosmos-sdk/types"
	txtypes "github.com/cosmos/cosmos-sdk/types/tx"
	"github.com/cosmos/cosmos-sdk/types/tx/signing"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	upgradetypes "github.com/cosmos/cosmos-sdk/x/upgrade/types"
	"github.com/cosmos/gogoproto/proto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/terra-money/core/v2/app/params"
	attestation "github.com/terra-money/core/v2/x/attestation/types"
	collateral "github.com/terra-money/core/v2/x/collateral/types"
	intents "github.com/terra-money/core/v2/x/intents/types"
	obligations "github.com/terra-money/core/v2/x/obligations/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	policy "github.com/terra-money/core/v2/x/policy/types"
	topics "github.com/terra-money/core/v2/x/topics/types"
)

const (
	gasLimit = 2_000_000
	gasFee   = 30_000
)

// network is what scripts/pledgeway/localnet writes about its chain.
type network struct {
	ChainID       string            `json:"chain_id"`
	Build         json.RawMessage   `json:"build"`
	GenesisSHA256 string            `json:"genesis_sha256"`
	Denom         string            `json:"denom"`
	DenomExponent int               `json:"denom_exponent"`
	GasDenom      string            `json:"gas_denom"`
	Accounts      map[string]string `json:"accounts"`
	RPC           string            `json:"rpc"`
	REST          string            `json:"rest"`
	GRPC          string            `json:"grpc"`
}

// node talks to the chain and controls its process through the localnet
// script.
type node struct {
	network
	home, script string
	ctx          client.Context
	conn         *grpc.ClientConn
	keys         keyring.Keyring
}

func openNode(home, script string) (*node, error) {
	n := &node{home: home, script: script}
	raw, err := os.ReadFile(filepath.Join(home, "localnet.json"))
	if err != nil {
		return nil, fmt.Errorf("start a chain with scripts/pledgeway/localnet up: %w", err)
	}
	if err := json.Unmarshal(raw, &n.network); err != nil {
		return nil, err
	}

	params.RegisterAddressesConfig()
	encoding := params.MakeEncodingConfig()
	std.RegisterInterfaces(encoding.InterfaceRegistry)
	for _, register := range []func(codectypes.InterfaceRegistry){
		authtypes.RegisterInterfaces, banktypes.RegisterInterfaces, upgradetypes.RegisterInterfaces,
		policy.RegisterInterfaces, attestation.RegisterInterfaces, intents.RegisterInterfaces,
		collateral.RegisterInterfaces, obligations.RegisterInterfaces, topics.RegisterInterfaces,
	} {
		register(encoding.InterfaceRegistry)
	}

	if n.keys, err = keyring.New(sdk.KeyringServiceName(), keyring.BackendTest, home, nil, encoding.Marshaler); err != nil {
		return nil, err
	}
	n.conn, err = grpc.NewClient(n.GRPC, grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.ForceCodec(codec.NewProtoCodec(encoding.InterfaceRegistry).GRPCCodec()), grpc.WaitForReady(true)))
	if err != nil {
		return nil, err
	}
	n.ctx = client.Context{}.WithCodec(encoding.Marshaler).WithInterfaceRegistry(encoding.InterfaceRegistry).
		WithTxConfig(encoding.TxConfig).WithChainID(n.ChainID).WithKeyring(n.keys)
	return n, nil
}

// restart kills the node with SIGKILL, starts it again on the same home and
// returns both process IDs.
func (n *node) restart() (before, after int, err error) {
	if before, err = n.pid(); err != nil {
		return
	}
	for _, command := range []string{"kill", "start"} {
		cmd := exec.Command(n.script, command, "--home", n.home)
		cmd.Stderr = os.Stderr
		if err = cmd.Run(); err != nil {
			return before, 0, fmt.Errorf("localnet %s: %w", command, err)
		}
	}
	after, err = n.pid()
	return
}

func (n *node) pid() (int, error) {
	raw, err := os.ReadFile(filepath.Join(n.home, "node.pid"))
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(string(raw)))
}

func (n *node) balance(ctx context.Context, address, denom string) (math.Int, error) {
	res, err := banktypes.NewQueryClient(n.conn).Balance(ctx, &banktypes.QueryBalanceRequest{Address: address, Denom: denom})
	if err != nil {
		return math.Int{}, err
	}
	return res.Balance.Amount, nil
}

// broadcast signs as the named account and returns the hash once the node
// has accepted the transaction into its mempool.
func (n *node) broadcast(ctx context.Context, signer string, msg sdk.Msg) (string, error) {
	res, err := authtypes.NewQueryClient(n.conn).AccountInfo(ctx, &authtypes.QueryAccountInfoRequest{Address: n.Accounts[signer]})
	if err != nil {
		return "", err
	}
	factory := clienttx.Factory{}.WithTxConfig(n.ctx.TxConfig).WithKeybase(n.keys).WithChainID(n.ChainID).
		WithSignMode(signing.SignMode_SIGN_MODE_DIRECT).WithGas(gasLimit).WithFees(fmt.Sprintf("%d%s", gasFee, n.GasDenom)).
		WithAccountNumber(res.Info.AccountNumber).WithSequence(res.Info.Sequence)
	builder, err := factory.BuildUnsignedTx(msg)
	if err != nil {
		return "", err
	}
	if err := clienttx.Sign(ctx, factory, signer, builder, true); err != nil {
		return "", err
	}
	raw, err := n.ctx.TxConfig.TxEncoder()(builder.GetTx())
	if err != nil {
		return "", err
	}
	sent, err := txtypes.NewServiceClient(n.conn).BroadcastTx(ctx, &txtypes.BroadcastTxRequest{
		TxBytes: raw, Mode: txtypes.BroadcastMode_BROADCAST_MODE_SYNC})
	if err != nil {
		return "", err
	}
	if sent.TxResponse.Code != 0 {
		return "", fmt.Errorf("%s was not accepted: %s", sdk.MsgTypeURL(msg), sent.TxResponse.RawLog)
	}
	return sent.TxResponse.TxHash, nil
}

// result waits until the transaction is in a block.
func (n *node) result(ctx context.Context, hash string) (*sdk.TxResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for {
		res, err := txtypes.NewServiceClient(n.conn).GetTx(ctx, &txtypes.GetTxRequest{Hash: hash})
		if err == nil {
			return res.TxResponse, nil
		}
		if status.Code(err) != codes.NotFound {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("transaction %s is in no block", hash)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// response decodes what the transaction's only message returned.
func response(res *sdk.TxResponse, into proto.Message) error {
	raw, err := hex.DecodeString(res.Data)
	if err != nil {
		return err
	}
	var data sdk.TxMsgData
	if err := proto.Unmarshal(raw, &data); err != nil {
		return err
	}
	if len(data.MsgResponses) != 1 {
		return errors.New("expected one message response")
	}
	return proto.Unmarshal(data.MsgResponses[0].Value, into)
}

// signed is a document signed away from the chain, with all that a third
// party needs to check it.
type signed struct {
	Signer       string          `json:"signer"`
	Domain       string          `json:"domain"`
	Document     json.RawMessage `json:"document"`
	SigningBytes string          `json:"signing_bytes_hex"`
	SHA256       string          `json:"sha256"`
	PublicKey    string          `json:"public_key_hex"`
	Signature    string          `json:"signature_hex"`

	publicKey, signature []byte
}

// signOffChain signs a document with an account's secp256k1 key.
func (n *node) signOffChain(account, domain string, doc pledgeway.Marshaler) (signed, error) {
	body, err := pledgeway.SigningBytes(domain, doc)
	if err != nil {
		return signed{}, err
	}
	signature, public, err := n.keys.Sign(account, body, signing.SignMode_SIGN_MODE_DIRECT)
	if err != nil {
		return signed{}, err
	}
	if !pledgeway.VerifySecp256k1(public.Bytes(), body, signature) {
		return signed{}, errors.New("the signature does not verify")
	}
	document, err := n.json(doc)
	return signed{
		Signer: account, Domain: domain, Document: document, SigningBytes: hex.EncodeToString(body),
		SHA256: pledgeway.HashHex(body), PublicKey: hex.EncodeToString(public.Bytes()), Signature: hex.EncodeToString(signature),
		publicKey: public.Bytes(), signature: signature,
	}, err
}

// json encodes a message the way the REST interface does.
func (n *node) json(m proto.Message) (json.RawMessage, error) { return n.ctx.Codec.MarshalJSON(m) }
