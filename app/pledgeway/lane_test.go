package pledgeway_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"cosmossdk.io/collections"
	"cosmossdk.io/log/v2"
	sdkmath "cosmossdk.io/math"
	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	abci "github.com/cometbft/cometbft/abci/types"
	cfg "github.com/cometbft/cometbft/config"
	cmted25519 "github.com/cometbft/cometbft/crypto/ed25519"
	cmtlog "github.com/cometbft/cometbft/libs/log"
	"github.com/cometbft/cometbft/mempool"
	"github.com/cometbft/cometbft/node"
	"github.com/cometbft/cometbft/p2p"
	"github.com/cometbft/cometbft/privval"
	tmproto "github.com/cometbft/cometbft/proto/tendermint/types"
	"github.com/cometbft/cometbft/proxy"
	tmtypes "github.com/cometbft/cometbft/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/crypto/keys/ed25519"
	"github.com/cosmos/cosmos-sdk/server"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	minttypes "github.com/cosmos/cosmos-sdk/x/mint/types"
	slashingtypes "github.com/cosmos/cosmos-sdk/x/slashing/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"

	terra_app "github.com/terra-money/core/v2/app"
	"github.com/terra-money/core/v2/app/config"
	intents "github.com/terra-money/core/v2/x/intents/types"
	marketdata "github.com/terra-money/core/v2/x/marketdata/types"
	riskkeeper "github.com/terra-money/core/v2/x/operationalrisk/keeper"
	risk "github.com/terra-money/core/v2/x/operationalrisk/types"
	perps "github.com/terra-money/core/v2/x/perpetuals/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	"github.com/terra-money/core/v2/x/pledgeway/markettest"
	policy "github.com/terra-money/core/v2/x/policy/types"
	priceoracle "github.com/terra-money/core/v2/x/priceoracle/types"
	voteext "github.com/terra-money/core/v2/x/voteext/types"
)

const (
	laneGas    = 1_000_000
	laneMarket = "acme/lane"
	laneMetal  = "ugold"
)

// laneWorld is the application with one perpetual market.
type laneWorld struct {
	*Chain
	ops int
}

func (w *laneWorld) op() string { w.ops++; return fmt.Sprint("lane-", w.ops) }

func (w *laneWorld) actor(name string) Actor { return newActor("lane " + name) }

func (w *laneWorld) who(name string) string { return w.actor(name).String() }

func (w *laneWorld) fund(name string, coins ...sdk.Coin) {
	w.t.Helper()
	require.NoError(w.t, w.App.Keepers.BankKeeper.MintCoins(w.Ctx, minttypes.ModuleName, coins))
	require.NoError(w.t, w.App.Keepers.BankKeeper.SendCoinsFromModuleToAccount(w.Ctx, minttypes.ModuleName, w.actor(name).Acc(), coins))
}

func (w *laneWorld) do(msg sdk.Msg, res proto.Message) {
	w.t.Helper()
	out, err := w.App.MsgServiceRouter().Handler(msg)(w.Ctx, msg)
	require.NoError(w.t, err, sdk.MsgTypeURL(msg))
	if res != nil {
		require.NoError(w.t, proto.Unmarshal(out.MsgResponses[0].Value, res))
	}
}

// laneQuote stores a price as the validators' votes would.
func laneQuote(ctx sdk.Context, app *terra_app.TerraApp, value int64) error {
	return app.Keepers.PriceOracleKeeper.Prices.Set(ctx, collections.Join("gold-usd", ctx.BlockHeight()), priceoracle.Price{
		Feed: "gold-usd", Version: 1, Value: sdkmath.NewInt(value), Decimals: 3, Base: "gold", Quote: "USD",
		SignedHeight: ctx.BlockHeight() - 1, AppliedHeight: ctx.BlockHeight(), ObservedAt: ctx.BlockTime().Unix(), Power: 3, TotalPower: 3,
	})
}

func (w *laneWorld) quote(value int64) {
	w.t.Helper()
	require.NoError(w.t, laneQuote(w.Ctx, w.App, value))
}

// order signs and submits an order and returns its ID.
func (w *laneWorld) order(name string, side perps.Side, lots, price uint64) string {
	w.t.Helper()
	revision, bps, err := w.App.Keepers.FeesKeeper.TradeFees().TradeFee(w.Ctx, laneMarket)
	require.NoError(w.t, err)
	p := perps.OrderPayload{Market: laneMarket, MarketVersion: 1, Side: side, Price: price}
	p.Fee.Revision, p.Fee.Bps = revision, bps
	payload, err := p.Marshal()
	require.NoError(w.t, err)
	kind := "acme/lane-order"
	doc := intents.IntentDoc{ChainId: ChainID, Type: kind, TypeVersion: 1, SchemaHash: pledgeway.Hash([]byte(kind)), Principal: w.who(name), Nonce: w.op(),
		Deadline: pledgeway.Deadline{Height: 1_000_000}, Denom: perps.Contract(laneMarket), Quantity: sdkmath.NewIntFromUint64(lots), Payload: payload}
	body, err := pledgeway.SigningBytes(pledgeway.IntentDomain, &doc)
	require.NoError(w.t, err)
	key := w.actor(name).Priv
	signature, err := key.Sign(body)
	require.NoError(w.t, err)
	var res intents.MsgSubmitIntentResponse
	w.do(&intents.MsgSubmitIntent{Submitter: w.who("keeper"), Doc: doc, PublicKey: key.PubKey().Bytes(), Signature: signature}, &res)
	return res.IntentId
}

// newLaneWorld has a position of alice's that can be sold whole, to an order
// of carol's.
func newLaneWorld(t *testing.T) (w *laneWorld, order string) {
	w = &laneWorld{Chain: New(t)}
	owner := w.who("owner")
	w.do(&policy.MsgCreateNamespace{Owner: owner, Name: "acme"}, nil)
	asset := func(denom string) marketdata.Ref {
		var res marketdata.MsgSetAssetResponse
		w.do(&marketdata.MsgSetAsset{Authority: w.Gov(), Asset: marketdata.Asset{ChainId: ChainID, Kind: marketdata.AssetKind_ASSET_KIND_BANK, Reference: denom, Symbol: denom, Decimals: 6}}, &res)
		return marketdata.Ref{Id: res.Binding.Id, Version: res.Binding.Version}
	}
	w.do(&priceoracle.MsgSetFeed{Authority: w.Gov(), Feed: priceoracle.Feed{
		Id: "gold-usd", Version: 1, Base: "gold", Quote: "USD", Decimals: 3, MinValue: sdkmath.OneInt(), MaxValue: sdkmath.NewInt(1_000_000_000),
		MaxAgeSeconds: 3_600, MaxAheadSeconds: 5, StaleAfterBlocks: 20, StaleAfterSeconds: 86_400, ActivationHeight: w.Height() + 1, Source: "fixture",
	}}, nil)
	w.do(&marketdata.MsgSetSource{Authority: w.Gov(), Source: marketdata.Source{
		Id: "gold-usd", Base: asset(laneMetal), Quote: asset(Denom), Decimals: 3, MaxAgeSeconds: 80_000, MinValue: sdkmath.ZeroInt(), MaxValue: sdkmath.ZeroInt(),
		Input: &marketdata.Source_Reference{Reference: &marketdata.Reference{Feed: "gold-usd", FeedVersion: 1, Base: "gold", Quote: "USD"}},
	}}, nil)
	w.do(&marketdata.MsgSetPin{Authority: w.Gov(), Pin: marketdata.Pin{BaseDenom: laneMetal, QuoteDenom: Denom, Source: marketdata.Ref{Id: "gold-usd", Version: 1}}}, nil)
	w.do(&intents.MsgRegisterType{Publisher: owner, Name: "acme/lane-order", Version: 1, Schema: "acme/lane-order", Handler: expected.HandlerPerpetualOrder, FillRule: intents.FillRule_FILL_RULE_PARTIAL}, nil)
	w.NextBlock(2)
	w.quote(100_000)
	for _, name := range []string{"owner", "alice", "bob", "carol", "eve", "keeper"} {
		w.fund(name, sdk.NewInt64Coin(config.BondDenom, 1_000_000_000), sdk.NewInt64Coin(Denom, 10_000_000_000))
	}

	var created perps.MsgCreateMarketResponse
	w.do(&perps.MsgCreateMarket{Owner: owner, Id: laneMarket, Config: perps.Config{
		InitialMarginBps: 1_000, MaintenanceMarginBps: 500, FullMarginBps: 200, CloseFactorBps: 2_500, LiquidationBandBps: 100, LiquidationFeeBps: 100,
		LiquidatorShareBps: 5_000, FillBandBps: 1_000, MaxOpenLots: 1_000_000, MaxPositionLots: 500_000, MinPositionLots: 1, MinInsurance: sdkmath.NewInt(1_000),
		LiquidationCost: sdkmath.OneInt(), MaxPriceAgeSeconds: 80_000, MaxBasisBps: 125, MinVolumeBps: 1, FundingPeriodSeconds: 3_600, FundingGraceSeconds: 600,
		FundingShareBps: 10_000, MaxFundingBps: 100, PremiumMaxAgeSeconds: 1_800, MinPremiumLots: 1,
	}, Terms: perps.Terms{QuoteDenom: Denom, IndexDenom: laneMetal, Lot: sdkmath.NewInt(1_000), Tick: sdkmath.NewInt(10),
		RiskAuthority: w.who("risk"), SettlementAuthority: w.who("settlement"), NoticeBlocks: 5, FinalPriceSeconds: 1_000}}, &created)
	handler := riskkeeper.NativeHandler(perps.ModuleName, 1)
	w.do(&risk.MsgRegisterScope{Owner: owner, NamespaceOwner: owner, Appointment: risk.Appointment_APPOINTMENT_GOVERNANCE, Version: risk.ScopeVersion{
		Scope: risk.ScopeID(risk.TypeMarket, laneMarket), Handler: handler, EventVersion: risk.EventVersion,
		Recovery: risk.RecoveryRule{Guardian: w.who("guardian"), Requester: owner, Reconciler: handler.Address, Authority: []string{w.who("recovery")}, Threshold: 1, DelayBlocks: 2, ExpiryBlocks: 50},
		Actions: []risk.Action{
			markettest.Permit(perps.ActionOpen, risk.State_STATE_NORMAL), markettest.Permit(perps.ActionReduce, risk.State_STATE_RESTRICTED),
			markettest.Permit(perps.ActionLiquidate, risk.State_STATE_RESTRICTED), markettest.Permit(perps.ActionWithdrawMargin, risk.State_STATE_NORMAL),
			markettest.Permit(perps.ActionExit, risk.State_STATE_EXIT_ONLY), markettest.Permit(risk.ActionReceive, risk.State_STATE_HALTED), markettest.Permit(risk.ActionRecord, risk.State_STATE_HALTED),
		},
	}}, nil)
	w.do(&perps.MsgFundInsurance{Payer: owner, OperationId: w.op(), Market: laneMarket, Amount: sdkmath.NewInt(1_000_000)}, nil)
	w.do(&perps.MsgActivateMarket{Authority: w.Gov(), Market: laneMarket, Commitment: created.Commitment}, nil)

	for name, amount := range map[string]int64{"alice": 1_011_000, "eve": 100_000_000, "carol": 100_000_000} {
		w.do(&perps.MsgDeposit{Payer: w.who(name), OperationId: "margin", Market: laneMarket, Trader: w.who(name), Amount: sdkmath.NewInt(amount)}, nil)
	}
	w.do(&perps.MsgSettleFills{Executor: w.who("keeper"), Market: laneMarket, Matches: []perps.Match{{FillId: w.op(), Lots: 100, Price: 10_000,
		BuyOrder: w.order("alice", perps.Side_SIDE_BUY, 100, 10_000), SellOrder: w.order("eve", perps.Side_SIDE_SELL, 100, 10_000)}}}, nil)
	w.NextBlock(1)
	w.quote(91_000)
	return w, w.order("carol", perps.Side_SIDE_BUY, 100, 9_100)
}

func (w *laneWorld) tx(name string, sequence uint64, msg sdk.Msg) []byte {
	return w.bid(name, sequence, laneGas*15/1000, msg)
}

func (w *laneWorld) bid(name string, sequence uint64, fee int64, msg sdk.Msg) []byte {
	w.t.Helper()
	a := w.actor(name)
	account := w.App.Keepers.AccountKeeper.GetAccount(w.Ctx, a.Acc())
	require.NotNil(w.t, account)
	tx, err := simtestutil.GenSignedMockTx(rand.New(rand.NewSource(1)), w.EncodingConfig.TxConfig, []sdk.Msg{msg},
		sdk.NewCoins(sdk.NewInt64Coin(config.BondDenom, fee)), laneGas, ChainID, []uint64{account.GetAccountNumber()}, []uint64{sequence}, a.Priv)
	require.NoError(w.t, err)
	raw, err := w.EncodingConfig.TxConfig.TxEncoder()(tx)
	require.NoError(w.t, err)
	return raw
}

func (w *laneWorld) sale(keeper, trader, order string) sdk.Msg {
	return &perps.MsgLiquidate{Liquidator: w.who(keeper), OperationId: w.op(), Market: laneMarket, Trader: w.who(trader), OrderId: order, Lots: 100, Price: 9_100}
}

func (w *laneWorld) send(name string) sdk.Msg {
	return banktypes.NewMsgSend(w.actor(name).Acc(), w.actor("eve").Acc(), sdk.NewCoins(sdk.NewInt64Coin(config.BondDenom, 1)))
}

// A proposal of the whole application starts with the liquidations. The one of a
// good position and the second one of the same position pay for their tries.
func TestLiquidationsGoFirstInAProposal(t *testing.T) {
	w, order := newLaneWorld(t)
	w.importInto(w.Export())
	sale, copied, bad := w.tx("keeper", 0, w.sale("keeper", "alice", order)), w.tx("bob", 0, w.sale("bob", "alice", order)), w.tx("eve", 0, w.sale("eve", "carol", order))
	after, last := w.tx("keeper", 1, w.send("keeper")), w.tx("eve", 1, w.send("eve"))
	txs := [][]byte{bad, last, sale, copied, after}
	for _, tx := range txs {
		res, err := w.App.CheckTx(&abci.RequestCheckTx{Tx: tx, Type: abci.CheckTxType_New})
		require.NoError(t, err)
		require.Zero(t, res.Code, res.Log)
	}
	height, now := w.Height()+1, w.Ctx.BlockTime().Add(5*time.Second)
	propose := func(txs ...[]byte) [][]byte {
		res, err := w.App.PrepareProposal(&abci.RequestPrepareProposal{Height: height, Time: now, MaxTxBytes: 1 << 20, Txs: txs})
		require.NoError(t, err)
		return res.Txs
	}
	require.Equal(t, [][]byte{bad, sale, copied}, propose(bad), "CometBFT does not hand over what is behind a full block")
	began := time.Now()
	proposal := propose(txs...)
	t.Logf("a proposal that tries three liquidations takes %s", time.Since(began))
	require.Equal(t, [][]byte{bad, sale, copied, last, after}, proposal)
	res, err := w.App.ProcessProposal(&abci.RequestProcessProposal{Height: height, Time: now, Txs: proposal})
	require.NoError(t, err)
	require.Equal(t, abci.ResponseProcessProposal_ACCEPT, res.Status)
	var codes []bool
	for _, r := range w.block(height, now, proposal...) {
		codes = append(codes, r.IsOK())
	}
	require.Equal(t, []bool{false, true, false, true, true}, codes)
	_, err = w.App.Keepers.PerpetualsKeeper.Liquidations.Get(w.Ctx, collections.Join(laneMarket, uint64(1)))
	require.NoError(t, err)
	height++
	require.Equal(t, [][]byte{last}, propose(last))
}

// laneNode is the application behind a real CometBFT node. The fixture has its
// own time, so the node's is moved.
type laneNode struct {
	*terra_app.TerraApp
	node  *node.Node
	shift time.Duration
	// plain leaves the lane out.
	plain bool
}

func (n *laneNode) CheckTx(req *abci.RequestCheckTx) (*abci.ResponseCheckTx, error) {
	if n.plain {
		return n.TerraApp.BaseApp.CheckTx(req)
	}
	return n.TerraApp.CheckTx(req)
}

func (n *laneNode) InitChain(req *abci.RequestInitChain) (*abci.ResponseInitChain, error) {
	req.Time = req.Time.Add(n.shift)
	return n.TerraApp.InitChain(req)
}

func (n *laneNode) PrepareProposal(req *abci.RequestPrepareProposal) (*abci.ResponsePrepareProposal, error) {
	req.Time = req.Time.Add(n.shift)
	return n.TerraApp.PrepareProposal(req)
}

func (n *laneNode) ProcessProposal(req *abci.RequestProcessProposal) (*abci.ResponseProcessProposal, error) {
	req.Time = req.Time.Add(n.shift)
	return n.TerraApp.ProcessProposal(req)
}

func (n *laneNode) FinalizeBlock(req *abci.RequestFinalizeBlock) (*abci.ResponseFinalizeBlock, error) {
	req.Time = req.Time.Add(n.shift)
	return n.TerraApp.FinalizeBlock(req)
}

func (n *laneNode) enter(tx []byte) error {
	var refused error
	err := n.node.Mempool().CheckTx(tx, func(r *abci.ResponseCheckTx) {
		if !r.IsOK() {
			refused = errors.New(r.Log)
		}
	}, mempool.TxInfo{})
	// Another node was faster.
	if errors.Is(err, mempool.ErrTxInCache) {
		return nil
	}
	return errors.Join(err, refused)
}

// Four CometBFT validators have mempools that somebody has filled for many
// blocks. A liquidation comes last and is in one of the next blocks with the
// lane, and behind all the others without it. Votes carry extensions.
func TestALiquidationPassesAFlood(t *testing.T) {
	const (
		validators = 4
		places     = 200
		blockGas   = 10 * laneGas
	)
	for _, plain := range []bool{false, true} {
		t.Run(map[bool]string{false: "with the lane", true: "without it"}[plain], func(t *testing.T) {
			w, order := newLaneWorld(t)
			keys := []cmted25519.PrivKey{cmted25519.GenPrivKeyFromSecret([]byte("pledgeway validator"))}
			// The fixture's own validator has never signed a block.
			own := sdk.ConsAddress(keys[0].PubKey().Address())
			require.NoError(t, w.App.Keepers.SlashingKeeper.SetValidatorSigningInfo(w.Ctx, own, slashingtypes.NewValidatorSigningInfo(own, w.Height(), 0, time.Unix(0, 0), false, 0)))
			for i := range validators - 1 {
				name := fmt.Sprint("validator", i)
				key := cmted25519.GenPrivKeyFromSecret([]byte(name))
				keys = append(keys, key)
				public, err := codectypes.NewAnyWithValue(&ed25519.PubKey{Key: key.PubKey().Bytes()})
				require.NoError(t, err)
				stake := sdk.NewCoin(config.BondDenom, sdk.DefaultPowerReduction)
				w.fund(name, stake)
				rate := sdkmath.LegacyNewDecWithPrec(10, 2)
				w.do(&stakingtypes.MsgCreateValidator{
					Description: stakingtypes.Description{Moniker: name}, Commission: stakingtypes.NewCommissionRates(rate, rate, rate),
					MinSelfDelegation: sdkmath.OneInt(), ValidatorAddress: sdk.ValAddress(w.actor(name).Acc()).String(), Pubkey: public, Value: stake,
				}, nil)
			}
			var flood [][]byte
			for i := range 3 * places {
				w.fund(fmt.Sprint("flood", i), sdk.NewInt64Coin(config.BondDenom, 1_000_000))
			}
			for i := range 3 * places {
				name := fmt.Sprint("flood", i)
				flood = append(flood, w.tx(name, 0, w.send(name)))
			}
			// Eve bids for the lane what eve will not have when it is due: a
			// transfer of all of it waits in front.
			const bids = 60
			away := banktypes.NewMsgSend(w.actor("eve").Acc(), w.actor("bob").Acc(), sdk.NewCoins(sdk.NewInt64Coin(config.BondDenom, 1_000_000_000-laneGas*15/1000)))
			unpaid := [][]byte{w.tx("eve", 0, away)}
			for i := range bids {
				unpaid = append(unpaid, w.bid("eve", uint64(i)+1, 10_000_000, w.sale("eve", "carol", order)))
			}
			flood = slices.Insert(flood, places/2, unpaid...)
			sale := w.tx("keeper", 0, w.sale("keeper", "alice", order))
			w.NextBlock(1)

			state, err := json.Marshal(w.Export())
			require.NoError(t, err)
			genesis := &tmtypes.GenesisDoc{ChainID: ChainID, GenesisTime: time.Now(), InitialHeight: w.Height() + 1, ConsensusParams: tmtypes.DefaultConsensusParams(), AppState: state}
			genesis.ConsensusParams.Block.MaxGas = blockGas
			genesis.ConsensusParams.ABCI.VoteExtensionsEnableHeight = genesis.InitialHeight + 1
			require.NoError(t, genesis.ValidateAndComplete())
			nodes := laneNodes(t, w, genesis, keys, places, plain)
			height := func() int64 { return nodes[0].node.BlockStore().Height() }
			require.Eventually(t, func() bool { return height() > genesis.InitialHeight+3 }, 2*time.Minute, 20*time.Millisecond)

			sent := 0
			for full := 0; full < validators; sent++ {
				require.Less(t, sent, len(flood))
				full = 0
				for _, n := range nodes {
					if err := n.enter(flood[sent]); err != nil {
						require.ErrorContains(t, err, map[bool]string{false: "the last places are for liquidations", true: "mempool is full"}[plain])
						full++
					}
				}
			}
			// The keeper's own node is not the one that proposes next.
			came, waiting := height(), nodes[1].node.Mempool().Size()
			err = nodes[1].enter(sale)
			for plain && err != nil {
				time.Sleep(10 * time.Millisecond)
				err = nodes[1].enter(sale)
			}
			require.NoError(t, err)

			var sold int64
			blocks := nodes[0].node.BlockStore()
			require.Eventually(t, func() bool {
				for h := came; h <= blocks.Height(); h++ {
					for i, tx := range blocks.LoadBlock(h).Txs {
						if string(tx) != string(sale) {
							continue
						}
						sold = h
						t.Logf("%d transactions were waiting, and the liquidation is number %d in the block %d after it came, of %d transactions", waiting, i, h-came, len(blocks.LoadBlock(h).Txs))
						require.True(t, voteext.IsCommitted(blocks.LoadBlock(h).Txs[0]))
						if !plain {
							require.Equal(t, 1, i)
						}
						return true
					}
				}
				return false
			}, 3*time.Minute, 20*time.Millisecond)
			if plain {
				require.Greater(t, sold-came, int64(places/2*laneGas/blockGas))
			} else {
				require.LessOrEqual(t, sold-came, int64(4))
			}
			require.Eventually(t, func() bool {
				for _, n := range nodes {
					if n.node.BlockStore().Height() < sold+2 {
						return false
					}
				}
				return true
			}, time.Minute, 20*time.Millisecond)
			for _, n := range nodes {
				require.Equal(t, blocks.LoadBlock(sold+1).AppHash, n.node.BlockStore().LoadBlock(sold+1).AppHash)
				require.NoError(t, n.node.Stop())
				n.node.Wait()
				ctx := n.NewUncachedContext(false, tmproto.Header{ChainID: ChainID, Height: n.LastBlockHeight()})
				_, err := n.Keepers.PerpetualsKeeper.Liquidations.Get(ctx, collections.Join(laneMarket, uint64(1)))
				require.NoError(t, err)
			}
		})
	}
}

func laneNodes(t *testing.T, w *laneWorld, genesis *tmtypes.GenesisDoc, keys []cmted25519.PrivKey, places int, plain bool) (nodes []*laneNode) {
	var configs []*cfg.Config
	var ids []*p2p.NodeKey
	var peers []string
	for range keys {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		c := cfg.TestConfig().SetRoot(t.TempDir())
		cfg.EnsureRoot(c.RootDir)
		c.P2P.ListenAddress = "tcp://" + l.Addr().String()
		require.NoError(t, l.Close())
		c.P2P.AllowDuplicateIP, c.P2P.AddrBookStrict, c.P2P.PexReactor = true, false, false
		c.RPC.ListenAddress = ""
		c.Mempool.Size = places
		c.Consensus.SetWalFile(c.RootDir + "/wal")
		c.Consensus.SkipTimeoutCommit = false
		c.Consensus.TimeoutPropose, c.Consensus.TimeoutPrevote, c.Consensus.TimeoutPrecommit, c.Consensus.TimeoutCommit = 5*time.Second, time.Second, time.Second, 300*time.Millisecond
		id := &p2p.NodeKey{PrivKey: cmted25519.GenPrivKey()}
		configs, ids, peers = append(configs, c), append(ids, id), append(peers, string(id.ID())+"@"+strings.TrimPrefix(c.P2P.ListenAddress, "tcp://"))
	}
	for i, c := range configs {
		c.P2P.PersistentPeers = strings.Join(append(append([]string{}, peers[:i]...), peers[i+1:]...), ",")
		n := &laneNode{shift: w.Ctx.BlockTime().Add(5 * time.Second).Sub(genesis.GenesisTime), plain: plain}
		n.TerraApp = terra_app.NewTerraApp(log.NewNopLogger(), dbm.NewMemDB(), nil, false, map[int64]bool{}, t.TempDir(), 0, w.EncodingConfig,
			simtestutil.AppOptionsMap{"mempool.recheck": c.Mempool.Recheck, "mempool.size": c.Mempool.Size, "mempool.max_txs_bytes": c.Mempool.MaxTxsBytes},
			wasmtypes.DefaultNodeConfig(), baseapp.SetChainID(ChainID))
		// Every block has a new price.
		n.SetBeginBlocker(func(ctx sdk.Context) (sdk.BeginBlock, error) {
			if err := laneQuote(ctx, n.TerraApp, 91_000); err != nil {
				return sdk.BeginBlock{}, err
			}
			return n.TerraApp.BeginBlocker(ctx)
		})
		require.NoError(t, n.LoadLatestVersion())
		key := privval.NewFilePV(keys[i], c.PrivValidatorKeyFile(), c.PrivValidatorStateFile())
		key.Save()
		var err error
		n.node, err = node.NewNode(c, key, ids[i], proxy.NewLocalClientCreator(server.NewCometABCIWrapper(n)),
			func() (*tmtypes.GenesisDoc, error) { return genesis, nil }, cfg.DefaultDBProvider, node.DefaultMetricsProvider(c.Instrumentation), cmtlog.NewNopLogger())
		require.NoError(t, err)
		require.NoError(t, n.node.Start())
		t.Cleanup(func() {
			if n.node.IsRunning() {
				_ = n.node.Stop()
				n.node.Wait()
			}
			_ = n.Close()
		})
		nodes = append(nodes, n)
	}
	return nodes
}
