package lane_test

import (
	"bytes"
	"errors"
	"fmt"
	"testing"
	"time"

	abci "github.com/cometbft/cometbft/abci/types"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	moduletestutil "github.com/cosmos/cosmos-sdk/types/module/testutil"
	"github.com/cosmos/cosmos-sdk/types/tx/signing"
	authsigning "github.com/cosmos/cosmos-sdk/x/auth/signing"
	"github.com/cosmos/cosmos-sdk/x/bank"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/app/lane"
	"github.com/terra-money/core/v2/x/perpetuals"
	perps "github.com/terra-money/core/v2/x/perpetuals/types"
)

const maxGas = 40_000_000

// world has accounts with sequences and positions that can be sold once.
type world struct {
	t       *testing.T
	enc     moduletestutil.TestEncodingConfig
	key     storetypes.StoreKey
	ctx     sdk.Context
	lane    *lane.Lane
	markets bool
	// tried is how many times a message ran, and wait how long each takes.
	tried int
	wait  time.Duration
	// refuse makes the application refuse a transaction.
	refuse bool
	seen   *abci.RequestPrepareProposal
}

func newWorld(t *testing.T, places, size int64) *world {
	w := &world{t: t, enc: moduletestutil.MakeTestEncodingConfig(bank.AppModuleBasic{}, perpetuals.AppModule{}), key: storetypes.NewKVStoreKey("test"), markets: true}
	w.ctx = testutil.DefaultContext(w.key, storetypes.NewTransientStoreKey("transient")).
		WithConsensusParams(cmtproto.ConsensusParams{Block: &cmtproto.BlockParams{MaxBytes: 1 << 20, MaxGas: maxGas}})
	w.lane = lane.New(lane.Options{
		Decode: w.enc.TxConfig.TxDecoder(), Ante: w.ante, Handler: func(sdk.Msg) baseapp.MsgServiceHandler { return w.run }, Sequence: w.sequence,
		Markets: func(sdk.Context) bool { return w.markets }, Places: places, Bytes: size,
	})
	return w
}

func (w *world) sequence(ctx sdk.Context, a sdk.AccAddress) uint64 {
	if b := ctx.KVStore(w.key).Get(a); b != nil {
		return sdk.BigEndianToUint64(b)
	}
	return 0
}

func (w *world) ante(ctx sdk.Context, tx sdk.Tx, _ bool) (sdk.Context, error) {
	signatures, err := tx.(authsigning.SigVerifiableTx).GetSignaturesV2()
	require.NoError(w.t, err)
	signers, err := tx.(authsigning.SigVerifiableTx).GetSigners()
	require.NoError(w.t, err)
	if now := w.sequence(ctx, signers[0]); now != signatures[0].Sequence {
		return ctx, sdkerrors.ErrWrongSequence
	}
	ctx.KVStore(w.key).Set(signers[0], sdk.Uint64ToBigEndian(signatures[0].Sequence+1))
	return ctx.WithGasMeter(storetypes.NewGasMeter(tx.(sdk.FeeTx).GetGas())), nil
}

func (w *world) run(ctx sdk.Context, m sdk.Msg) (*sdk.Result, error) {
	w.tried++
	time.Sleep(w.wait)
	switch trader := m.(*perps.MsgLiquidate).Trader; trader {
	case "panic":
		panic("no such position")
	case "greedy":
		ctx.GasMeter().ConsumeGas(1<<40, "greedy")
		return nil, nil
	case "again":
		return &sdk.Result{}, nil
	default:
		if !ctx.KVStore(w.key).Has([]byte(trader)) {
			return nil, errors.New("the position is good")
		}
		ctx.KVStore(w.key).Delete([]byte(trader))
		return &sdk.Result{Events: []abci.Event{{Type: "PositionLiquidated"}}}, nil
	}
}

// failing makes positions that can be sold.
func (w *world) failing(traders ...string) {
	for _, trader := range traders {
		w.ctx.KVStore(w.key).Set([]byte(trader), []byte{1})
	}
}

type option struct {
	sequence uint64
	fee      int64
	gas      uint64
	memo     int
	noKey    bool
}

func (w *world) tx(sender string, o option, msgs ...func(from string) sdk.Msg) []byte {
	w.t.Helper()
	key := secp256k1.GenPrivKeyFromSecret([]byte(sender)).PubKey()
	b := w.enc.TxConfig.NewTxBuilder()
	var all []sdk.Msg
	for _, m := range msgs {
		all = append(all, m(sdk.AccAddress(key.Address()).String()))
	}
	require.NoError(w.t, b.SetMsgs(all...))
	if o.gas == 0 {
		o.gas = 400_000
	}
	b.SetGasLimit(o.gas)
	b.SetFeeAmount(sdk.NewCoins(sdk.NewInt64Coin("uluna", o.fee)))
	b.SetMemo(string(bytes.Repeat([]byte("m"), o.memo)))
	signature := signing.SignatureV2{PubKey: key, Sequence: o.sequence, Data: &signing.SingleSignatureData{SignMode: signing.SignMode_SIGN_MODE_DIRECT, Signature: []byte("s")}}
	if o.noKey {
		signature.PubKey = nil
	}
	require.NoError(w.t, b.SetSignatures(signature))
	out, err := w.enc.TxConfig.TxEncoder()(b.GetTx())
	require.NoError(w.t, err)
	return out
}

func sell(trader string) func(string) sdk.Msg {
	return func(from string) sdk.Msg {
		return &perps.MsgLiquidate{Liquidator: from, OperationId: "1", Market: "m", Trader: trader, OrderId: "o", Lots: 1, Price: 1}
	}
}

func send(from string) sdk.Msg { return &banktypes.MsgSend{FromAddress: from, ToAddress: from} }

func (w *world) check(kind abci.CheckTxType, tx []byte) bool {
	w.t.Helper()
	res, err := w.lane.CheckTx(func([]byte) sdk.Context { return w.ctx }, &abci.RequestCheckTx{Tx: tx, Type: kind}, func(*abci.RequestCheckTx) (*abci.ResponseCheckTx, error) {
		if w.refuse {
			return &abci.ResponseCheckTx{Code: 1}, nil
		}
		return &abci.ResponseCheckTx{}, nil
	})
	require.NoError(w.t, err)
	return res.IsOK()
}

func (w *world) enter(txs ...[]byte) {
	w.t.Helper()
	for _, tx := range txs {
		require.True(w.t, w.check(abci.CheckTxType_New, tx))
	}
}

// propose returns what the handler behind the lane is given.
func (w *world) propose(txs ...[]byte) [][]byte {
	w.t.Helper()
	next := func(_ sdk.Context, req *abci.RequestPrepareProposal) (*abci.ResponsePrepareProposal, error) {
		w.seen = req
		return &abci.ResponsePrepareProposal{Txs: req.Txs}, nil
	}
	res, err := w.lane.PrepareProposalHandler(next)(w.ctx, &abci.RequestPrepareProposal{Height: 2, MaxTxBytes: 1 << 20, Txs: txs})
	require.NoError(w.t, err)
	return res.Txs
}

func TestLiquidationsGoFirst(t *testing.T) {
	w := newWorld(t, 0, 0)
	w.failing("a", "b")
	flood := [][]byte{w.tx("eve", option{}, send), w.tx("eve", option{sequence: 1}, send)}
	low, high := w.tx("keeper", option{fee: 1}, sell("a")), w.tx("other", option{fee: 2, noKey: true}, sell("b"))
	w.enter(append(flood, low, high)...)
	// One is in what CometBFT hands over and one is not.
	require.Equal(t, [][]byte{high, low, flood[0], flood[1]}, w.propose(flood[0], low, flood[1]))
	require.True(t, w.ctx.KVStore(w.key).Has([]byte("a")), "the tries change nothing")

	w.lane.Decided([][]byte{high})
	require.Equal(t, [][]byte{low, flood[0]}, w.propose(flood[0]))
	w.refuse = true
	require.False(t, w.check(abci.CheckTxType_Recheck, low))
	require.Equal(t, [][]byte{flood[0]}, w.propose(flood[0]))
}

func TestOthersAreLeftAsTheyAre(t *testing.T) {
	w := newWorld(t, 0, 0)
	w.failing("a")
	flood := w.tx("eve", option{}, send)
	req := &abci.RequestPrepareProposal{Txs: [][]byte{flood}, MaxTxBytes: 1 << 20}
	same := func() {
		t.Helper()
		_, err := w.lane.PrepareProposalHandler(func(_ sdk.Context, got *abci.RequestPrepareProposal) (*abci.ResponsePrepareProposal, error) {
			require.Same(t, req, got)
			return &abci.ResponsePrepareProposal{}, nil
		})(w.ctx, req)
		require.NoError(t, err)
	}
	w.enter(flood)
	same()
	w.enter(w.tx("mixed", option{}, sell("a"), send), w.tx("long", option{memo: lane.MaxTxBytes}, sell("a")))
	same()
	require.Zero(t, w.tried)
	for i, trader := range []string{"good", "panic", "greedy", "again"} {
		w.enter(w.tx(trader, option{}, sell(trader)))
		same()
		require.Greater(t, w.tried, i)
	}
	good := w.tx("keeper", option{}, sell("a"))
	w.enter(good)
	w.markets = false
	w.tried = 0
	same()
	require.Zero(t, w.tried)
	w.markets = true
	require.Equal(t, [][]byte{good, flood}, w.propose(flood))
}

func TestOnePositionIsSoldOnce(t *testing.T) {
	w := newWorld(t, 0, 0)
	w.failing("a")
	first, second := w.tx("one", option{fee: 2}, sell("a")), w.tx("two", option{fee: 1}, sell("a"))
	w.enter(second, first)
	require.Equal(t, [][]byte{first}, w.propose())
}

func TestSequenceOfASender(t *testing.T) {
	w := newWorld(t, 0, 0)
	w.failing("a", "b", "c", "d")
	first, second := w.tx("keeper", option{fee: 1}, sell("a")), w.tx("keeper", option{fee: 9, sequence: 1}, sell("b"))
	// The one before this is not a liquidation, so it waits.
	pending, waits := w.tx("other", option{}, send), w.tx("other", option{fee: 5, sequence: 1}, sell("c"))
	after := w.tx("keeper", option{sequence: 2}, send)
	w.enter(first, second, after, pending, waits)
	require.Equal(t, [][]byte{first, second, after, pending, waits}, w.propose(first, second, after, pending, waits))
	require.Equal(t, 2, w.tried)

	// Once the block with it is there, the liquidation is next.
	w.ctx.KVStore(w.key).Set(sdk.AccAddress(secp256k1.GenPrivKeyFromSecret([]byte("other")).PubKey().Address()), sdk.Uint64ToBigEndian(1))
	w.ctx.KVStore(w.key).Set(sdk.AccAddress(secp256k1.GenPrivKeyFromSecret([]byte("keeper")).PubKey().Address()), sdk.Uint64ToBigEndian(3))
	require.Equal(t, [][]byte{waits}, w.propose())
}

func TestTheShareHolds(t *testing.T) {
	w := newWorld(t, 0, 0)
	var txs [][]byte
	for i := range 40 {
		name := fmt.Sprint("t", i)
		w.failing(name)
		txs = append(txs, w.tx(name, option{fee: 10, gas: 1_000_000}, sell(name)))
	}
	w.enter(txs...)
	require.Equal(t, txs[:maxGas/lane.Share/1_000_000], w.propose())

	// Gas that no block has room for is not tried.
	w.failing("huge")
	w.enter(w.tx("huge", option{fee: 1 << 40, gas: maxGas/lane.Share + 1}, sell("huge")))
	require.Equal(t, txs[:maxGas/lane.Share/1_000_000], w.propose())

	limit := int64(2000)
	first := w.lane.PrepareProposalHandler(func(_ sdk.Context, req *abci.RequestPrepareProposal) (*abci.ResponsePrepareProposal, error) {
		size := 0
		for _, tx := range req.Txs {
			size += len(tx)
		}
		require.NotEmpty(t, req.Txs)
		require.LessOrEqual(t, size, int(limit/lane.Share))
		require.Equal(t, limit, req.MaxTxBytes)
		return &abci.ResponsePrepareProposal{}, nil
	})
	_, err := first(w.ctx, &abci.RequestPrepareProposal{MaxTxBytes: limit})
	require.NoError(t, err)
}

func TestTheTriesAreBounded(t *testing.T) {
	w := newWorld(t, 0, 0)
	w.failing("a")
	for i := range 2 * lane.MaxWaiting {
		w.enter(w.tx(fmt.Sprint("eve", i), option{fee: 10, gas: 100_000}, sell("good")))
	}
	keeper := w.tx("keeper", option{fee: 9, gas: 100_000}, sell("a"))
	w.enter(keeper)
	require.Empty(t, w.propose())
	require.LessOrEqual(t, w.tried, lane.MaxTries)

	// Little gas at the same price does not come first, and a keeper who pays
	// more does, also when the lane is full.
	better := w.tx("keeper", option{fee: 21, gas: 2 * lane.TryGas}, sell("a"))
	w.enter(better)
	require.Equal(t, [][]byte{better}, w.propose())

	// What has failed is behind what has not been tried.
	w = newWorld(t, 0, 0)
	w.failing("a")
	for i := range lane.MaxTries {
		w.enter(w.tx(fmt.Sprint("eve", i), option{fee: 20}, sell("good")))
	}
	w.enter(keeper)
	w.wait = lane.MaxTime / 4
	began := time.Now()
	require.Empty(t, w.propose())
	require.LessOrEqual(t, w.tried, 4)
	require.Less(t, time.Since(began), 4*lane.MaxTime)
	w.wait = 0
	var got [][]byte
	for range 3 {
		if got = w.propose(); len(got) > 0 {
			break
		}
	}
	require.Equal(t, [][]byte{keeper}, got)
}

func TestLastPlacesAreForLiquidations(t *testing.T) {
	const places = 100
	w := newWorld(t, places, 1<<30)
	w.failing("a", "b")
	full := func() {
		t.Helper()
		for i := range places - places/lane.Reserve {
			require.True(t, w.check(abci.CheckTxType_Recheck, w.tx(fmt.Sprint("eve", i), option{}, send)))
		}
	}
	full()
	require.False(t, w.check(abci.CheckTxType_New, w.tx("eve", option{}, send)))
	require.False(t, w.check(abci.CheckTxType_New, w.tx("bad", option{}, sell("good"))))
	good := w.tx("keeper", option{}, sell("a"))
	w.enter(good)
	require.False(t, w.check(abci.CheckTxType_New, w.tx("copy", option{}, sell("a"))), "one position takes one place")
	w.enter(w.tx("keeper", option{sequence: 1}, sell("b")))
	require.Equal(t, good, w.propose()[0])

	// Without markets nothing is refused.
	w.markets = false
	w.enter(w.tx("eve", option{}, send))
	w.markets = true

	// A block makes room.
	w.lane.Committed()
	w.enter(w.tx("eve", option{}, send))

	// The tries between two blocks are bounded too.
	w.lane.Committed()
	full()
	w.wait, w.tried = lane.MaxCheckTime/2+time.Millisecond, 0
	for range 5 {
		require.False(t, w.check(abci.CheckTxType_New, w.tx("bad", option{}, sell("good"))))
	}
	require.Equal(t, 2, w.tried)

	w = newWorld(t, places, 1000)
	require.False(t, w.check(abci.CheckTxType_New, w.tx("eve", option{memo: 1000}, send)), "bytes are limited like places")
}
