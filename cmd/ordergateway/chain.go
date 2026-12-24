package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/client/grpc/cmtservice"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	cryptotypes "github.com/cosmos/cosmos-sdk/crypto/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	txtypes "github.com/cosmos/cosmos-sdk/types/tx"
	"github.com/cosmos/cosmos-sdk/types/tx/signing"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	consensustypes "github.com/cosmos/cosmos-sdk/x/consensus/types"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/terra-money/core/v2/cmd/ordergateway/entry"
	collateral "github.com/terra-money/core/v2/x/collateral/types"
	intents "github.com/terra-money/core/v2/x/intents/types"
	market "github.com/terra-money/core/v2/x/marketexecution/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	topics "github.com/terra-money/core/v2/x/topics/types"
)

// node is the gateway's own connection to the chain. Clients never see it.
type node struct {
	chainID  string
	blocks   cmtservice.ServiceClient
	accounts authtypes.QueryClient
	txs      txtypes.ServiceClient
	intents  intents.QueryClient
	market   market.QueryClient
	topics   topics.QueryClient
	// funds, bank and params are for an audit.
	funds  collateral.QueryClient
	bank   banktypes.QueryClient
	params consensustypes.QueryClient
}

// dial connects with the SDK's encoding. gRPC's default panics on a message
// with a math.Int of its own.
func dial(target string, options ...grpc.DialOption) (*grpc.ClientConn, error) {
	return grpc.NewClient(target, append(options, grpc.WithDefaultCallOptions(grpc.ForceCodec(entry.Codec.GRPCCodec())))...)
}

func newNode(conn grpc.ClientConnInterface, chainID string) *node {
	return &node{
		chainID: chainID, blocks: cmtservice.NewServiceClient(conn), accounts: authtypes.NewQueryClient(conn), txs: txtypes.NewServiceClient(conn),
		intents: intents.NewQueryClient(conn), market: market.NewQueryClient(conn), topics: topics.NewQueryClient(conn),
		funds: collateral.NewQueryClient(conn), bank: banktypes.NewQueryClient(conn), params: consensustypes.NewQueryClient(conn),
	}
}

// clock is a committed block.
type clock struct{ height, unix int64 }

func (c clock) passed(d pledgeway.Deadline) bool {
	return d.Height > 0 && c.height >= d.Height || d.UnixTime > 0 && c.unix >= d.UnixTime
}

// head returns the last committed block, and refuses another chain's.
func (n *node) head(ctx context.Context) (clock, error) {
	c, _, err := n.last(ctx)
	return c, err
}

// last is the head with its hash.
func (n *node) last(ctx context.Context) (clock, string, error) {
	res, err := n.blocks.GetLatestBlock(ctx, &cmtservice.GetLatestBlockRequest{})
	if err != nil {
		return clock{}, "", err
	}
	if res.SdkBlock == nil {
		return clock{}, "", errors.New("the node has no block")
	}
	h := res.SdkBlock.Header
	if h.ChainID != n.chainID {
		return clock{}, "", fmt.Errorf("the node is on chain %.80q and not %s", h.ChainID, n.chainID)
	}
	var hash string
	if res.BlockId != nil {
		hash = fmt.Sprintf("%X", res.BlockId.Hash)
	}
	return clock{h.Height, h.Time.Unix()}, hash, nil
}

// block is a committed block with its transactions.
type block struct {
	clock
	txs [][]byte
}

func (b *block) has(hash string) bool {
	return b.raw(hash) != nil
}

// raw returns a transaction of the block by its hash, or nil.
func (b *block) raw(hash string) []byte {
	if i := slices.IndexFunc(b.txs, func(tx []byte) bool { return strings.EqualFold(hash, hashOf(tx)) }); i >= 0 {
		return b.txs[i]
	}
	return nil
}

func (n *node) block(ctx context.Context, height int64) (*block, error) {
	res, err := n.blocks.GetBlockByHeight(ctx, &cmtservice.GetBlockByHeightRequest{Height: height})
	if err != nil {
		return nil, err
	}
	if res.SdkBlock == nil || res.SdkBlock.Header.Height != height || res.SdkBlock.Header.ChainID != n.chainID {
		return nil, fmt.Errorf("the node does not have block %d", height)
	}
	return &block{clock{height, res.SdkBlock.Header.Time.Unix()}, res.SdkBlock.Data.Txs}, nil
}

// room is the most that a block can have. Zero is no limit.
type room struct{ bytes, gas int64 }

// room returns the limits that the state after a block sets for the next one.
// Zero is the latest state.
func (n *node) room(ctx context.Context, height int64) (room, error) {
	var header metadata.MD
	res, err := n.params.Params(at(ctx, height), &consensustypes.QueryParamsRequest{}, grpc.Header(&header))
	if err != nil {
		return room{}, err
	}
	if res.Params == nil || res.Params.Block == nil {
		return room{}, errors.New("the node does not say how large a block can be")
	}
	if seen, err := heightOf(header); err != nil || height > 0 && seen != height {
		return room{}, fmt.Errorf("the node answers for height %d and not %d", seen, height)
	}
	return room{max(res.Params.Block.MaxBytes, 0), max(res.Params.Block.MaxGas, 0)}, nil
}

// content is what a transaction says for itself. A message that this program
// does not know is nil.
type content struct {
	messages []sdk.Msg
	gas      uint64
	// sender pays for it. It is empty when the transaction does not show a key.
	sender string
}

// contents reads a transaction. A block can also have data that is none.
func contents(tx []byte) (c content) {
	var raw txtypes.TxRaw
	var body txtypes.TxBody
	var auth txtypes.AuthInfo
	if raw.Unmarshal(tx) != nil || body.Unmarshal(raw.BodyBytes) != nil || auth.Unmarshal(raw.AuthInfoBytes) != nil {
		return c
	}
	c.messages = unpack(body.Messages)
	if auth.Fee != nil {
		c.gas, c.sender = auth.Fee.GasLimit, auth.Fee.Payer
	}
	if c.sender == "" && len(auth.SignerInfos) > 0 {
		var key cryptotypes.PubKey
		if entry.Codec.InterfaceRegistry().UnpackAny(auth.SignerInfos[0].PublicKey, &key) == nil && key != nil {
			c.sender = sdk.AccAddress(key.Address()).String()
		}
	}
	return c
}

func unpack(anys []*codectypes.Any) (out []sdk.Msg) {
	for _, any := range anys {
		var m sdk.Msg
		if err := entry.Codec.InterfaceRegistry().UnpackAny(any, &m); err != nil {
			m = nil
		}
		out = append(out, m)
	}
	return out
}

// heightOf is the height of the state that answered a query.
func heightOf(header metadata.MD) (int64, error) {
	v := header.Get("x-cosmos-block-height")
	if len(v) != 1 {
		return 0, errors.New("the node does not say at which height it answered")
	}
	return strconv.ParseInt(v[0], 10, 64)
}

// account is an account and the height at which it was read.
type account struct {
	number, sequence uint64
	height           int64
}

func (n *node) account(ctx context.Context, address string) (account, error) {
	var header metadata.MD
	res, err := n.accounts.AccountInfo(ctx, &authtypes.QueryAccountInfoRequest{Address: address}, grpc.Header(&header))
	if err != nil {
		return account{}, err
	}
	if res.Info == nil {
		return account{}, fmt.Errorf("the node knows nothing of %s", address)
	}
	height, err := heightOf(header)
	return account{res.Info.AccountNumber, res.Info.Sequence, height}, err
}

// result is a committed transaction, or a node's refusal to take one.
type result struct {
	height    int64
	codespace string
	code      uint32
	log       string
	// unix is the time of the block, and messages what the transaction asked
	// for. A message that this program does not know is nil.
	unix     int64
	messages []sdk.Msg
}

func (r result) is(errs ...*errorsmod.Error) bool {
	for _, e := range errs {
		if r.codespace == e.Codespace() && r.code == e.ABCICode() {
			return true
		}
	}
	return false
}

func (r result) String() string { return fmt.Sprintf("%s/%d: %s", r.codespace, r.code, r.log) }

// send offers a transaction to the node. An error leaves it open whether the
// node has it.
func (n *node) send(ctx context.Context, tx []byte) (result, error) {
	res, err := n.txs.BroadcastTx(ctx, &txtypes.BroadcastTxRequest{TxBytes: tx, Mode: txtypes.BroadcastMode_BROADCAST_MODE_SYNC})
	if err != nil {
		return result{}, err
	}
	if res.TxResponse == nil {
		return result{}, errors.New("the node gave no answer")
	}
	r := result{codespace: res.TxResponse.Codespace, code: res.TxResponse.Code, log: res.TxResponse.RawLog}
	if r.is(sdkerrors.ErrTxInMempoolCache) {
		return result{}, nil
	}
	return r, nil
}

// find returns a committed transaction, or nil. The node's index can be
// behind its state, so nil alone proves nothing.
func (n *node) find(ctx context.Context, hash string) (*result, error) {
	res, err := n.txs.GetTx(ctx, &txtypes.GetTxRequest{Hash: hash})
	if missing(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	r := res.TxResponse
	if r == nil || r.Height <= 0 {
		return nil, nil
	}
	out := result{height: r.Height, codespace: r.Codespace, code: r.Code, log: r.RawLog}
	if at, err := time.Parse(time.RFC3339, r.Timestamp); err == nil {
		out.unix = at.Unix()
	}
	if res.Tx != nil && res.Tx.Body != nil {
		out.messages = unpack(res.Tx.Body.Messages)
	}
	return &out, nil
}

// clock is the block that the transaction is in.
func (r result) clock() clock { return clock{r.height, r.unix} }

func missing(err error) bool {
	s, ok := status.FromError(err)
	return ok && err != nil && (s.Code() == codes.NotFound || strings.Contains(s.Message(), "not found"))
}

// final reports whether the chain would refuse the request for ever: a deadline
// passed, or a nonce or a reservation was used, which happens once. In doubt a
// request stays open, because trying it again costs nothing and giving it up
// can cost the client a trade.
func (r result) final(q entry.Signed) bool {
	switch {
	case r.is(pledgeway.ErrExpired, pledgeway.ErrConflict):
		return true
	// A mandate's limit can have room again, and a mandate can start later.
	case r.is(pledgeway.ErrInsufficient, pledgeway.ErrState):
		return q.Kind == entry.KindPlace && q.Request.Place.MandateId == ""
	}
	return false
}

// opened returns the height at which the chain took an intent, or zero with
// the height of the state that does not have it.
func (n *node) opened(ctx context.Context, id string) (opened, height int64, err error) {
	var header metadata.MD
	res, err := n.intents.Intent(ctx, &intents.QueryIntentRequest{Id: id}, grpc.Header(&header))
	if err == nil {
		return res.Intent.OpenedHeight, 0, nil
	}
	if !missing(err) {
		return 0, 0, err
	}
	height, err = heightOf(header)
	return 0, height, err
}

// command returns a settlement's command, or nil with the height of the state
// that does not have it.
func (n *node) command(ctx context.Context, topic, id string) (*topics.Command, int64, error) {
	var header metadata.MD
	res, err := n.topics.Command(ctx, &topics.QueryCommandRequest{Topic: topic, CommandId: id}, grpc.Header(&header))
	if err == nil {
		return &res.Command, 0, nil
	}
	if !missing(err) {
		return nil, 0, err
	}
	height, err := heightOf(header)
	return nil, height, err
}

// entered is the block in which a topic got an entry, or zero when the topic no
// longer has it.
func (n *node) entered(ctx context.Context, topic string, sequence uint64) (int64, error) {
	res, err := n.topics.Entries(ctx, &topics.QueryEntriesRequest{Topic: topic, After: sequence - 1, Limit: 1})
	if err != nil || res.Gap || len(res.Entries) == 0 || res.Entries[0].Sequence != sequence {
		return 0, err
	}
	return res.Entries[0].Height, nil
}

// takes says why the state after a block would refuse an order without a
// mandate, or nothing. It reads what others can change: the market, its fee and
// the reservation. An honest gateway signs a reason for anything else.
func (n *node) takes(ctx context.Context, o market.OrderPayload, height int64) (why string, err error) {
	ctx = at(ctx, height)
	same := func(h metadata.MD) error {
		if seen, err := heightOf(h); err != nil || seen != height {
			return fmt.Errorf("the node answers for height %d and not %d", seen, height)
		}
		return nil
	}
	var one, two, three metadata.MD
	m, err := n.market.Market(ctx, &market.QueryMarketRequest{Id: o.Market}, grpc.Header(&one))
	if err == nil {
		err = same(one)
	}
	if err != nil {
		return "", err
	}
	f, err := n.market.Fee(ctx, &market.QueryFeeRequest{Market: o.Market}, grpc.Header(&two))
	if err == nil {
		err = same(two)
	}
	if err != nil {
		return "", err
	}
	r, err := n.funds.Reservation(ctx, &collateral.QueryReservationRequest{Id: o.Reservation}, grpc.Header(&three))
	if err == nil {
		err = same(three)
	}
	switch {
	case err != nil:
		return "", err
	case m.Market.Paused:
		return "the market was paused", nil
	case o.Lots < m.Market.MinLots:
		return "the market took larger orders only", nil
	case o.Fee != f.Fee:
		return "the market had another fee", nil
	case !r.Reservation.IsActive():
		return "the order's funds were not set aside", nil
	}
	return "", nil
}

// trade returns the height at which an acceptance was settled with a quote, or
// zero.
func (n *node) trade(ctx context.Context, quote, accept string) (settled, height int64, err error) {
	var header metadata.MD
	res, err := n.market.Trade(ctx, &market.QueryTradeRequest{AcceptId: accept}, grpc.Header(&header))
	if err == nil && res.Trade.QuoteId == quote {
		return res.Trade.Height, 0, nil
	}
	if err == nil {
		height, err = heightOf(header)
		return 0, height, err
	}
	if !missing(err) {
		return 0, 0, err
	}
	height, err = heightOf(header)
	return 0, height, err
}

// has reports whether the chain had a request after a block, with the answer of
// exactly that height.
func (n *node) has(ctx context.Context, topic string, q entry.Signed, height int64) (has bool, err error) {
	ctx = at(ctx, height)
	var came, seen int64
	switch {
	case q.Kind == entry.KindCancel:
		var who account
		who, err = n.account(ctx, q.Signer)
		has, seen = who.sequence > q.Sequence, who.height
	case command(q):
		var c *topics.Command
		c, seen, err = n.command(ctx, topic, q.DigestHex())
		has = c != nil
	case q.Kind == entry.KindSettle:
		came, seen, err = n.trade(ctx, q.Request.Settle.Terms.QuoteId, q.Request.Settle.Terms.AcceptId)
		has = came > 0
	default:
		came, seen, err = n.opened(ctx, q.DigestHex())
		has = came > 0
	}
	if err == nil && (!has || q.Kind == entry.KindCancel) && seen != height {
		err = fmt.Errorf("the node answers for height %d and not %d", seen, height)
	}
	return has, err
}

// at asks for the state after a block and not the latest. Zero is the latest.
func at(ctx context.Context, height int64) context.Context {
	if height == 0 {
		return ctx
	}
	return metadata.AppendToOutgoingContext(ctx, "x-cosmos-block-height", strconv.FormatInt(height, 10))
}

// waits reports whether the book gives the result that a matcher signed, and
// the market is paused or its next batch is not due yet.
func (n *node) waits(ctx context.Context, t entry.SettleTerms, height int64) (bool, error) {
	agrees, open, err := n.batch(ctx, t, height)
	return agrees && !open, err
}

// batch compares a settlement with the market after a block. agrees means that
// it is the result of the next batch, and open that the next block can take it.
func (n *node) batch(ctx context.Context, t entry.SettleTerms, height int64) (agrees, open bool, err error) {
	var header metadata.MD
	p, err := n.market.Preview(at(ctx, height), &market.QueryPreviewRequest{Market: t.Market}, grpc.Header(&header))
	if err != nil {
		return false, false, err
	}
	m, err := n.market.Market(at(ctx, height), &market.QueryMarketRequest{Id: t.Market})
	if err != nil {
		return false, false, err
	}
	seen, err := heightOf(header)
	return p.Result.Lots > 0 && p.Result.Number == t.Number && bytes.Equal(p.Digest, t.Digest), !m.Market.Paused && p.NextHeight <= seen+1, err
}

// envelope is what a relayed transaction has besides its messages.
type envelope struct {
	key      *secp256k1.PrivKey
	account  account
	gas      uint64
	fee      sdk.Coins
	timeout  int64
	messages []sdk.Msg
}

func (n *node) build(e envelope) ([]byte, error) {
	body := txtypes.TxBody{TimeoutHeight: uint64(e.timeout)}
	for _, m := range e.messages {
		any, err := codectypes.NewAnyWithValue(m)
		if err != nil {
			return nil, err
		}
		body.Messages = append(body.Messages, any)
	}
	public, err := codectypes.NewAnyWithValue(e.key.PubKey())
	if err != nil {
		return nil, err
	}
	auth := txtypes.AuthInfo{
		SignerInfos: []*txtypes.SignerInfo{{
			PublicKey: public, Sequence: e.account.sequence,
			ModeInfo: &txtypes.ModeInfo{Sum: &txtypes.ModeInfo_Single_{Single: &txtypes.ModeInfo_Single{Mode: signing.SignMode_SIGN_MODE_DIRECT}}},
		}},
		Fee: &txtypes.Fee{Amount: e.fee, GasLimit: e.gas},
	}
	raw := txtypes.TxRaw{}
	if raw.BodyBytes, err = body.Marshal(); err != nil {
		return nil, err
	}
	if raw.AuthInfoBytes, err = auth.Marshal(); err != nil {
		return nil, err
	}
	signed, err := (&txtypes.SignDoc{BodyBytes: raw.BodyBytes, AuthInfoBytes: raw.AuthInfoBytes, ChainId: n.chainID, AccountNumber: e.account.number}).Marshal()
	if err != nil {
		return nil, err
	}
	signature, err := e.key.Sign(signed)
	if err != nil {
		return nil, err
	}
	raw.Signatures = [][]byte{signature}
	return raw.Marshal()
}

func hashOf(tx []byte) string { return strings.ToUpper(pledgeway.HashHex(tx)) }

func addressOf(key *secp256k1.PrivKey) string { return sdk.AccAddress(key.PubKey().Address()).String() }

// feeFor is the fee of a transaction at a gas price, rounded up.
func feeFor(price sdk.DecCoin, gas uint64) sdk.Coins {
	return sdk.NewCoins(sdk.NewCoin(price.Denom, price.Amount.MulInt(sdkmath.NewIntFromUint64(gas)).Ceil().TruncateInt()))
}
