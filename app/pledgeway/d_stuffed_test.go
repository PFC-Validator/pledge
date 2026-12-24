package pledgeway_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"slices"
	"testing"
	"time"

	"cosmossdk.io/log/v2"
	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	abci "github.com/cometbft/cometbft/abci/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	txtypes "github.com/cosmos/cosmos-sdk/types/tx"
	"github.com/cosmos/cosmos-sdk/types/tx/signing"
	authsign "github.com/cosmos/cosmos-sdk/x/auth/signing"
	"github.com/cosmos/cosmos-sdk/x/authz"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/cosmos/cosmos-sdk/x/feegrant"
	"github.com/stretchr/testify/require"

	terra_app "github.com/terra-money/core/v2/app"
	"github.com/terra-money/core/v2/app/config"
	"github.com/terra-money/core/v2/app/lane"
	perps "github.com/terra-money/core/v2/x/perpetuals/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// dPaying is how a transaction is sent.
type dPaying struct {
	sequence uint64
	fee      int64
	gas      uint64
	granter  string
}

const dFee = 15_000 // the fee for a million gas

func (w *dWorld) signed(name string, p dPaying, msgs ...sdk.Msg) []byte {
	w.t.Helper()
	if p.gas == 0 {
		p.gas = 1_000_000
	}
	a, config2 := newActor("d "+name), w.EncodingConfig.TxConfig
	account := w.App.Keepers.AccountKeeper.GetAccount(w.Ctx, a.Acc())
	require.NotNil(w.t, account, name)
	b := config2.NewTxBuilder()
	require.NoError(w.t, b.SetMsgs(msgs...))
	b.SetFeeAmount(sdk.NewCoins(sdk.NewInt64Coin(config.BondDenom, p.fee)))
	b.SetGasLimit(p.gas)
	if p.granter != "" {
		b.SetFeeGranter(newActor("d " + p.granter).Acc())
	}
	mode := signing.SignMode_SIGN_MODE_DIRECT
	data := &signing.SingleSignatureData{SignMode: mode}
	signature := signing.SignatureV2{PubKey: a.Priv.PubKey(), Data: data, Sequence: p.sequence}
	require.NoError(w.t, b.SetSignatures(signature))
	bytes, err := authsign.GetSignBytesAdapter(context.Background(), config2.SignModeHandler(), mode, authsign.SignerData{
		Address: a.String(), ChainID: ChainID, AccountNumber: account.GetAccountNumber(), Sequence: p.sequence, PubKey: a.Priv.PubKey()}, b.GetTx())
	require.NoError(w.t, err)
	data.Signature, err = a.Priv.Sign(bytes)
	require.NoError(w.t, err)
	require.NoError(w.t, b.SetSignatures(signature))
	raw, err := config2.TxEncoder()(b.GetTx())
	require.NoError(w.t, err)
	return raw
}

func (w *dWorld) luna(name string, amount int64) {
	w.fund(name, sdk.NewInt64Coin(config.BondDenom, amount))
}

func (w *dWorld) gift(from string, amount int64) sdk.Msg {
	return banktypes.NewMsgSend(newActor("d "+from).Acc(), newActor("d eve").Acc(), sdk.NewCoins(sdk.NewInt64Coin(config.BondDenom, amount)))
}

func (w *dWorld) selling(keeper, trader, order string, lots uint64) sdk.Msg {
	return &perps.MsgLiquidate{Liquidator: w.who(keeper), OperationId: w.op(), Market: dGoldPerp, Trader: w.who(trader), OrderId: order, Lots: lots, Price: 9_100}
}

// enter puts a transaction into this node's mempool.
func (w *dWorld) enter(txs ...[]byte) {
	w.t.Helper()
	for _, tx := range txs {
		res, err := w.App.CheckTx(&abci.RequestCheckTx{Tx: tx, Type: abci.CheckTxType_New})
		require.NoError(w.t, err)
		require.Zero(w.t, res.Code, res.Log)
	}
}

func (w *dWorld) propose(txs ...[]byte) [][]byte {
	w.t.Helper()
	res, err := w.App.PrepareProposal(&abci.RequestPrepareProposal{Height: w.Height() + 1, Time: w.Ctx.BlockTime().Add(5 * time.Second), MaxTxBytes: 1 << 20, Txs: txs})
	require.NoError(w.t, err)
	return res.Txs
}

// failing has two positions, alice's and bob's, that lose their margin, and
// orders of carol's to take them over.
func dFailing(t *testing.T, prepare func(*dWorld)) (w *dWorld, order string) {
	w = dNew(t)
	w.perp(dGoldPerp, dGold, 1_000_000_000)
	for _, name := range []string{"dave", "carol"} {
		w.margin(name, dGoldPerp, 100_000_000_000)
	}
	for _, name := range []string{"alice", "bob"} {
		w.margin(name, dGoldPerp, 101_100_000)
		require.NoError(t, w.trade(name, "dave", dGoldPerp, 10_000, 10_000))
	}
	w.next(1)
	for _, name := range []string{"keeper", "eve"} {
		w.luna(name, 1_000_000_000)
	}
	if prepare != nil {
		prepare(w)
	}
	w.price[dGold] = 91_000
	w.next(1)
	order = w.perpOrder("carol", dGoldPerp, perps.Side_SIDE_BUY, 20_000, 9_100, false)
	w.importInto(w.Export())
	return w, order
}

// High-fee bids that are never paid do not keep a working liquidation that
// pays the usual fee out of the next proposal, whether one sender waits behind
// a transfer that empties it or many payers behind a revoke of their grants.
func TestDBidsThatAreNeverPaidDoNotFillTheLane(t *testing.T) {
	const high = 3_000_000
	try := func(t *testing.T, w *dWorld, order string, first []byte, bids [][]byte, payer string) {
		before := w.has(w.who(payer), config.BondDenom)
		w.enter(first)
		w.enter(bids...)
		sale := w.signed("keeper", dPaying{fee: dFee}, w.selling("keeper", "alice", order, 10_000))
		w.enter(sale)
		// The mempool is long, and what CometBFT hands over ends before eve's.
		proposal := w.propose()
		found := slices.ContainsFunc(proposal, func(tx []byte) bool { return string(tx) == string(sale) })

		// What eve pays once their turn comes.
		paid := 0
		for _, r := range w.block(w.Height()+1, w.Ctx.BlockTime().Add(5*time.Second), append([][]byte{first}, bids[:50]...)...) {
			if r.IsOK() {
				paid++
			}
		}
		left := w.has(w.who(payer), config.BondDenom)
		t.Logf("%d bids of %d each. The payer had %d and has %d, and %d of 51 transactions worked", len(bids), high, before, left, paid)
		require.True(t, found, "the liquidation is not in a proposal of %d", len(proposal))
	}
	t.Run("one sender, waiting for its turn", func(t *testing.T) {
		w, order := dFailing(t, nil)
		var bids [][]byte
		for i := range lane.MaxWaiting {
			bids = append(bids, w.signed("eve", dPaying{sequence: uint64(i) + 1, fee: high}, w.selling("eve", "carol", order, 1)))
		}
		away := banktypes.NewMsgSend(newActor("d eve").Acc(), newActor("d keeper").Acc(), sdk.NewCoins(sdk.NewInt64Coin(config.BondDenom, 1_000_000_000-dFee)))
		try(t, w, order, w.signed("eve", dPaying{fee: dFee}, away), bids, "eve")
	})
	t.Run("many senders, one grant of fees", func(t *testing.T) {
		names := make([]string, lane.MaxTries)
		w, order := dFailing(t, func(w *dWorld) {
			for i := range names {
				names[i] = fmt.Sprint("bidder", i)
				w.luna(names[i], 1)
				grant, err := feegrant.NewMsgGrantAllowance(&feegrant.BasicAllowance{}, newActor("d eve").Acc(), newActor("d "+names[i]).Acc())
				require.NoError(w.t, err)
				w.do(grant, nil)
			}
		})
		var bids [][]byte
		var revoke []sdk.Msg
		for _, name := range names {
			r := feegrant.NewMsgRevokeAllowance(newActor("d eve").Acc(), newActor("d "+name).Acc())
			revoke = append(revoke, &r)
			bids = append(bids, w.signed(name, dPaying{fee: high, granter: "eve"}, w.selling(name, "carol", order, 1)))
		}
		try(t, w, order, w.signed("eve", dPaying{fee: 10 * dFee, gas: 10_000_000}, revoke...), bids, "eve")
	})
}

// A keeper sends two liquidations. Somebody else is faster with the first, and
// the second still works. The app has only ordered transactions.
func TestDALostRaceDoesNotStopAKeeper(t *testing.T) {
	w, order := dFailing(t, nil)
	lost := w.signed("keeper", dPaying{fee: dFee}, w.selling("keeper", "alice", order, 10_000))
	second := w.signed("keeper", dPaying{sequence: 1, fee: dFee}, w.selling("keeper", "bob", order, 10_000))
	faster := w.signed("eve", dPaying{fee: 2 * dFee}, w.selling("eve", "alice", order, 10_000))
	w.enter(lost, second, faster)
	proposal := w.propose()
	require.Contains(t, proposal, faster)
	require.Contains(t, proposal, second, "%d transactions", len(proposal))
	w.block(w.Height()+1, w.Ctx.BlockTime().Add(5*time.Second), proposal...)
	require.Zero(t, w.perpPosition("bob", dGoldPerp).Lots)
}

// The longest that anybody can keep a proposer busy: as many large
// transactions as the lane tries, each with sales that work and one at the end
// that does not.
func TestDTheWorstLoadLeavesTimeToPropose(t *testing.T) {
	names := make([]string, lane.MaxTries)
	w, order := dFailing(t, func(w *dWorld) {
		for i := range names {
			names[i] = fmt.Sprint("busy", i)
			w.luna(names[i], 1_000_000_000)
		}
	})
	for _, sales := range []int{0, 1, 10, 35} {
		var txs [][]byte
		for i, name := range names {
			var msgs []sdk.Msg
			for range sales {
				msgs = append(msgs, w.selling(name, "alice", order, 1))
			}
			msgs = append(msgs, w.selling(name, "carol", order, 1))
			txs = append(txs, w.signed(name, dPaying{sequence: uint64(0), fee: int64(i+1) * 1_000 * int64(sales+1), gas: uint64(sales+1) * 600_000}, msgs...))
		}
		require.Less(t, len(txs[0]), lane.MaxTxBytes)
		before := w.Export()
		w.enter(txs...)
		began := time.Now()
		proposal := w.propose()
		took := time.Since(began)
		began = time.Now()
		w.propose()
		t.Logf("%d sales in each of %d transactions of %d bytes: %s, again %s, %d chosen", sales, len(txs), len(txs[0]), took, time.Since(began), len(proposal))
		require.Less(t, took, 500*time.Millisecond)
		w.importInto(before)
	}
}

// A mempool that is almost full reads transactions before the application
// checks them. Nothing that anybody can send may take the node down.
func TestDNoBytesBreakTheLane(t *testing.T) {
	w, order := dFailing(t, nil)
	l := lane.New(lane.Options{
		Decode: w.EncodingConfig.TxConfig.TxDecoder(), Places: 1, Bytes: 1,
		Ante:     func(ctx sdk.Context, _ sdk.Tx, _ bool) (sdk.Context, error) { return ctx, nil },
		Handler:  func(sdk.Msg) baseapp.MsgServiceHandler { return nil },
		Sequence: func(sdk.Context, sdk.AccAddress) uint64 { return 0 },
		Markets:  func(sdk.Context) bool { return true },
	})
	panics := map[string]int{}
	check := func(what string, bz []byte) {
		defer func() {
			if r := recover(); r != nil {
				panics[fmt.Sprintf("%s: %.120v", what, r)]++
			}
		}()
		_, _ = l.CheckTx(func([]byte) sdk.Context { return w.Ctx }, &abci.RequestCheckTx{Tx: bz, Type: abci.CheckTxType_New},
			func(*abci.RequestCheckTx) (*abci.ResponseCheckTx, error) { return nil, pledgeway.ErrState })
		l.Committed()
	}
	good := w.signed("keeper", dPaying{fee: dFee}, w.selling("keeper", "alice", order, 1))
	check("as it is", good)

	for what, change := range map[string]func(*txtypes.TxBody, *txtypes.AuthInfo, *txtypes.TxRaw){
		"no fee": func(_ *txtypes.TxBody, a *txtypes.AuthInfo, _ *txtypes.TxRaw) { a.Fee = nil },
		"an empty fee coin": func(_ *txtypes.TxBody, a *txtypes.AuthInfo, _ *txtypes.TxRaw) {
			a.Fee.Amount = sdk.Coins{{Denom: config.BondDenom}}
		},
		"no signer": func(_ *txtypes.TxBody, a *txtypes.AuthInfo, _ *txtypes.TxRaw) { a.SignerInfos = nil },
		"no mode":   func(_ *txtypes.TxBody, a *txtypes.AuthInfo, _ *txtypes.TxRaw) { a.SignerInfos[0].ModeInfo = nil },
		"an empty mode": func(_ *txtypes.TxBody, a *txtypes.AuthInfo, _ *txtypes.TxRaw) {
			a.SignerInfos[0].ModeInfo = &txtypes.ModeInfo{}
		},
		"an empty multisig": func(_ *txtypes.TxBody, a *txtypes.AuthInfo, _ *txtypes.TxRaw) {
			a.SignerInfos[0].ModeInfo = &txtypes.ModeInfo{Sum: &txtypes.ModeInfo_Multi_{Multi: &txtypes.ModeInfo_Multi{}}}
		},
		"no key":             func(_ *txtypes.TxBody, a *txtypes.AuthInfo, _ *txtypes.TxRaw) { a.SignerInfos[0].PublicKey = nil },
		"no signature":       func(_ *txtypes.TxBody, _ *txtypes.AuthInfo, r *txtypes.TxRaw) { r.Signatures = nil },
		"an empty signature": func(_ *txtypes.TxBody, _ *txtypes.AuthInfo, r *txtypes.TxRaw) { r.Signatures = [][]byte{nil} },
		"an empty message":   func(b *txtypes.TxBody, _ *txtypes.AuthInfo, _ *txtypes.TxRaw) { b.Messages[0].Value = nil },
	} {
		var raw txtypes.TxRaw
		var body txtypes.TxBody
		var auth txtypes.AuthInfo
		require.NoError(t, raw.Unmarshal(good))
		require.NoError(t, body.Unmarshal(raw.BodyBytes))
		require.NoError(t, auth.Unmarshal(raw.AuthInfoBytes))
		change(&body, &auth, &raw)
		var err error
		raw.BodyBytes, err = body.Marshal()
		require.NoError(t, err)
		raw.AuthInfoBytes, err = auth.Marshal()
		require.NoError(t, err)
		bz, err := raw.Marshal()
		require.NoError(t, err)
		check(what, bz)
	}
	r := rand.New(rand.NewSource(*dSeed))
	for range 30_000 {
		bz := slices.Clone(good)
		for range 1 + r.Intn(3) {
			bz[r.Intn(len(bz))] = byte(r.Intn(256))
		}
		check("changed bytes", bz)
	}
	require.Empty(t, panics)
}

// The same bytes in a node whose mempool is almost full, and in one whose is
// not. The application itself refuses them.
func TestDANodeRefusesWhatHasNoFee(t *testing.T) {
	w, order := dFailing(t, nil)
	var raw txtypes.TxRaw
	require.NoError(t, raw.Unmarshal(w.signed("keeper", dPaying{fee: dFee}, w.selling("keeper", "alice", order, 1))))
	var auth txtypes.AuthInfo
	require.NoError(t, auth.Unmarshal(raw.AuthInfoBytes))
	auth.Fee = nil
	raw.AuthInfoBytes, _ = auth.Marshal()
	bz, err := raw.Marshal()
	require.NoError(t, err)
	req := &abci.RequestCheckTx{Tx: bz, Type: abci.CheckTxType_New}
	genesis := w.Export()
	for _, places := range []int{5_000, 20} {
		app := terra_app.NewTerraApp(log.NewNopLogger(), dbm.NewMemDB(), nil, true, map[int64]bool{}, t.TempDir(), 0, w.EncodingConfig,
			simtestutil.AppOptionsMap{"mempool.recheck": true, "mempool.size": places, "mempool.max_txs_bytes": 1 << 30}, wasmtypes.DefaultNodeConfig(), baseapp.SetChainID(ChainID))
		t.Cleanup(func() { _ = app.Close() })
		n := *w.Chain
		n.App = app
		state, err := json.Marshal(genesis)
		require.NoError(t, err)
		n.initChain(state, w.Height()+1, w.Ctx.BlockTime().Add(5*time.Second))
		for i := range 19 {
			res, err := app.CheckTx(&abci.RequestCheckTx{Tx: w.signed("eve", dPaying{sequence: uint64(i), fee: dFee}, w.gift("eve", 1)), Type: abci.CheckTxType_New})
			require.NoError(t, err)
			require.Zero(t, res.Code, res.Log)
		}
		require.NotPanics(t, func() {
			res, err := app.CheckTx(req)
			require.True(t, err != nil || !res.IsOK())
		}, "with %d places", places)
	}
}

// Nothing else goes first, whatever it is wrapped in or bundled with, and a
// sale that fails in the block has paid.
func TestDOnlySalesGoFirst(t *testing.T) {
	w, order := dFailing(t, nil)
	before := w.has(w.who("keeper"), config.BondDenom)
	exec := authz.NewMsgExec(newActor("d eve").Acc(), []sdk.Msg{w.selling("eve", "alice", order, 1)})
	w.enter(w.signed("eve", dPaying{fee: 10 * dFee}, &exec), w.signed("eve", dPaying{sequence: 1, fee: 10 * dFee}, w.selling("eve", "alice", order, 1), w.gift("eve", 1)))
	require.Empty(t, w.propose())
	sale := w.signed("keeper", dPaying{fee: dFee}, w.selling("keeper", "alice", order, 10_000))
	w.enter(sale)
	require.Equal(t, [][]byte{sale}, w.propose())

	// Here a faster sale of the same position is in front of it.
	faster := w.signed("eve", dPaying{fee: dFee}, w.selling("eve", "alice", order, 10_000))
	res := w.block(w.Height()+1, w.Ctx.BlockTime().Add(5*time.Second), faster, sale)
	require.True(t, res[0].IsOK(), res[0].Log)
	require.False(t, res[1].IsOK())
	require.EqualValues(t, dFee, before-w.has(w.who("keeper"), config.BondDenom))
}
