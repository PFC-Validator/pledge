// Package pledgeway_test runs the acceptance criteria of the Pledgeway specs
// against the whole application. The tests know the messages, the queries and
// the published signing rules, and nothing about the keepers.
package pledgeway_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand"
	"reflect"
	"sort"
	"testing"
	"time"
	"unsafe"

	errorsmod "cosmossdk.io/errors"
	"cosmossdk.io/log/v2"
	sdkmath "cosmossdk.io/math"
	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	abci "github.com/cometbft/cometbft/abci/types"
	cmted25519 "github.com/cometbft/cometbft/crypto/ed25519"
	tmproto "github.com/cometbft/cometbft/proto/tendermint/types"
	tmtypes "github.com/cometbft/cometbft/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	cryptotypes "github.com/cosmos/cosmos-sdk/crypto/types"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/cosmos/cosmos-sdk/types/module"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"

	terra_app "github.com/terra-money/core/v2/app"
	"github.com/terra-money/core/v2/app/config"
	appparams "github.com/terra-money/core/v2/app/params"
	"github.com/terra-money/core/v2/app/test_helpers"

	attestation "github.com/terra-money/core/v2/x/attestation/types"
	collateral "github.com/terra-money/core/v2/x/collateral/types"
	intents "github.com/terra-money/core/v2/x/intents/types"
	obligations "github.com/terra-money/core/v2/x/obligations/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	policy "github.com/terra-money/core/v2/x/policy/types"
	topics "github.com/terra-money/core/v2/x/topics/types"
)

const (
	// ChainID is the chain of the shared fixture.
	ChainID = "Pledgeway-1"
	// Denom is the fixture's six-decimal test dollar.
	Denom = "utusd"
	// Denom2 is a second asset.
	Denom2 = "uteur"
	// Wealth is how much of each asset a funded account starts with.
	Wealth = 10_000_000
)

// pledgewayModules are the modules under test.
var pledgewayModules = []string{
	"policy", "attestation", "intents", "collateral", "obligations", "topics", "operationalrisk", "agents",
	"payments", "jobs", "routes", "dispatch", "randomness", "voteext", "priceoracle", "listoracle",
	"fees", "marketdata", "ticker", "vaults", "marketexecution", "marketprivacy", "marketapps",
	"liquidationqueue", "marketrisk", "poolguard", "perpetuals", "lpbook", "incentives", "liquidity",
}

// actors are the accounts of the fixture. The rich ones start with Wealth of
// Denom and Denom2. Everyone has gas money. Any other name passed to
// Chain.Actor is a valid key with no account on the chain.
var actors = map[string]bool{
	"operator": false, "second": false, "mallory": true, "stranger": false,
	"buyer": false, "issuer-recovery": false,
	"funder": true, "supplier": false, "supplier2": false, "servicer": true, "resolver": false,
	"erp": false, "worker": false, "worker2": false,
	"guardian": false, "recovery1": false, "recovery2": false, "recovery3": false,
	"guarantor": true, "claimant": false,
}

// Actor is a named account. Its key depends only on the name.
type Actor struct {
	Name string
	Priv *secp256k1.PrivKey
}

func newActor(name string) Actor {
	return Actor{name, secp256k1.GenPrivKeyFromSecret([]byte("pledgeway fixture " + name))}
}

func (a Actor) Acc() sdk.AccAddress { return sdk.AccAddress(a.Priv.PubKey().Address()) }

// String is the account's bech32 address.
func (a Actor) String() string { return a.Acc().String() }

// Chain is one running application. Messages run as transactions do: all the
// messages of a transaction take effect, or none.
//
// In a plain chain, Tx runs the messages through the message router in a
// cached context, and the test moves the height itself. In a live chain
// (NewLive), Tx signs a real transaction, puts it in a block of its own and
// commits it, so every Tx also moves the height by one.
type Chain struct {
	test_helpers.AppTestSuite

	t    testing.TB
	id   string
	live bool
	txs  *int // counts transactions, across every view of the chain

	// GasLimit, when not zero, is the gas limit of a plain chain's
	// transactions. Running out of it is an ordinary error.
	GasLimit uint64
	// Events are those of the last transaction that succeeded.
	Events []abci.Event
}

// Option changes a chain's genesis.
type Option func(cdc appparams.EncodingConfig, genesis map[string]json.RawMessage)

// New starts a plain chain at height 1.
func New(t testing.TB, options ...Option) *Chain { return start(t, ChainID, false, options...) }

// NewWithID starts a plain chain with another chain ID.
func NewWithID(t testing.TB, id string, options ...Option) *Chain {
	return start(t, id, false, options...)
}

// NewLive starts a chain that takes only signed transactions in real blocks.
// Messages of the governance account cannot be sent on it.
func NewLive(t testing.TB, options ...Option) *Chain { return start(t, ChainID, true, options...) }

func start(t testing.TB, id string, live bool, options ...Option) *Chain {
	t.Helper()
	appparams.RegisterAddressesConfig()
	c := &Chain{t: t, id: id, live: live, txs: new(int)}
	c.EncodingConfig = terra_app.MakeEncodingConfig()
	c.boot(dbm.NewMemDB())

	cdc := c.EncodingConfig.Marshaler
	names := make([]string, 0, len(actors))
	for name := range actors {
		names = append(names, name)
	}
	sort.Strings(names)
	var accounts []authtypes.GenesisAccount
	var balances []banktypes.Balance
	for i, name := range names {
		a := newActor(name)
		coins := sdk.NewCoins(sdk.NewInt64Coin(config.BondDenom, 1_000_000_000))
		if actors[name] {
			coins = coins.Add(sdk.NewInt64Coin(Denom, Wealth)).Add(sdk.NewInt64Coin(Denom2, Wealth))
		}
		accounts = append(accounts, authtypes.NewBaseAccount(a.Acc(), a.Priv.PubKey(), uint64(i), 0))
		balances = append(balances, banktypes.Balance{Address: a.String(), Coins: coins})
	}
	validator := tmtypes.NewValidator(cmted25519.GenPrivKeyFromSecret([]byte("pledgeway validator")).PubKey(), 1)
	genesis, err := simtestutil.GenesisStateWithValSet(cdc, terra_app.NewDefaultGenesisState(cdc),
		tmtypes.NewValidatorSet([]*tmtypes.Validator{validator}), accounts, balances...)
	require.NoError(t, err)
	terra_app.GenesisState(genesis).SetDefaultTerraConfig(cdc)
	bondWith(cdc.MustUnmarshalJSON, cdc.MustMarshalJSON, genesis)
	for _, option := range options {
		option(c.EncodingConfig, genesis)
	}
	state, err := json.Marshal(genesis)
	require.NoError(t, err)
	c.initChain(state, 1, time.Unix(1_800_000_000, 0).UTC())
	return c
}

// bondWith makes the genesis validator's stake the application's bond denom.
func bondWith(read func([]byte, proto.Message), write func(proto.Message) []byte, genesis map[string]json.RawMessage) {
	if sdk.DefaultBondDenom == config.BondDenom {
		return
	}
	var bank banktypes.GenesisState
	read(genesis[banktypes.ModuleName], &bank)
	bonded := authtypes.NewModuleAddress(stakingtypes.BondedPoolName).String()
	for i, b := range bank.Balances {
		if b.Address == bonded {
			bank.Balances[i].Coins = sdk.NewCoins(sdk.NewCoin(config.BondDenom, b.Coins.AmountOf(sdk.DefaultBondDenom)))
		}
	}
	stake := sdk.NewCoin(sdk.DefaultBondDenom, sdk.DefaultPowerReduction)
	bank.Supply = bank.Supply.Sub(stake).Add(sdk.NewCoin(config.BondDenom, stake.Amount))
	genesis[banktypes.ModuleName] = write(&bank)
}

// boot builds an application over a database and loads what it holds. With no
// options, InitChain also checks every module's invariants.
func (c *Chain) boot(db dbm.DB) {
	c.DB = db
	c.App = terra_app.NewTerraApp(log.NewNopLogger(), db, nil, true, map[int64]bool{}, c.t.TempDir(), 0,
		c.EncodingConfig, simtestutil.EmptyAppOptions{}, wasmtypes.DefaultNodeConfig(), baseapp.SetChainID(c.id))
	app := c.App
	c.t.Cleanup(func() { _ = app.Close() })
}

func (c *Chain) initChain(state []byte, height int64, now time.Time) {
	c.t.Helper()
	_, err := c.App.InitChain(&abci.RequestInitChain{
		ChainId: c.id, InitialHeight: height, Time: now,
		ConsensusParams: simtestutil.DefaultConsensusParams, AppStateBytes: state,
	})
	require.NoError(c.t, err)
	c.block(height, now)
}

// block finalizes and commits one real block and reads the new state.
func (c *Chain) block(height int64, now time.Time, txs ...[]byte) []*abci.ExecTxResult {
	c.t.Helper()
	res, err := c.App.FinalizeBlock(&abci.RequestFinalizeBlock{Height: height, Time: now, Txs: txs, NextValidatorsHash: []byte{1}})
	require.NoError(c.t, err)
	_, err = c.App.Commit()
	require.NoError(c.t, err)
	c.setCtx(c.App.NewContextLegacy(true, tmproto.Header{ChainID: c.id, Height: height, Time: now}))
	return res.TxResults
}

func (c *Chain) setCtx(ctx sdk.Context) {
	c.Ctx = ctx.WithEventManager(sdk.NewEventManager())
	c.QueryHelper = &baseapp.QueryServiceTestHelper{GRPCQueryRouter: c.App.GRPCQueryRouter(), Ctx: c.Ctx}
}

// On returns the same chain reporting to another test, for use in a subtest.
// Changes the subtest makes stay.
func (c *Chain) On(t testing.TB) *Chain {
	d := &Chain{t: t, id: c.id, live: c.live, txs: c.txs, Events: c.Events}
	d.App, d.DB, d.EncodingConfig = c.App, c.DB, c.EncodingConfig
	d.setCtx(c.Ctx)
	return d
}

// Fork runs f on a copy of a plain chain's state and drops what f changes. It
// is a cheap way to get a fresh fixture.
func (c *Chain) Fork(t *testing.T, name string, f func(t *testing.T, c *Chain)) {
	t.Helper()
	require.False(t, c.live, "a live chain cannot be forked")
	t.Run(name, func(t *testing.T) {
		d := c.On(t)
		ctx, _ := c.Ctx.CacheContext()
		d.setCtx(ctx)
		f(t, d)
	})
}

// Actor returns a named account.
func (c *Chain) Actor(name string) Actor { return newActor(name) }

// Gov is the address of the governance account.
func (c *Chain) Gov() string { return authtypes.NewModuleAddress(govtypes.ModuleName).String() }

// Escrow is the address of the collateral module account.
func (c *Chain) Escrow() sdk.AccAddress { return authtypes.NewModuleAddress("collateral") }

func (c *Chain) Height() int64 { return c.Ctx.BlockHeight() }
func (c *Chain) Unix() int64   { return c.Ctx.BlockTime().Unix() }

// In is the deadline n blocks from now.
func (c *Chain) In(n int64) pledgeway.Deadline { return pledgeway.Deadline{Height: c.Height() + n} }

// NextBlock ends the block and begins the next, n times. A block takes five
// seconds.
func (c *Chain) NextBlock(n int64) {
	c.t.Helper()
	for range n {
		now := c.Ctx.BlockTime().Add(5 * time.Second)
		if c.live {
			c.block(c.Height()+1, now)
			continue
		}
		_, err := c.App.EndBlocker(c.Ctx)
		require.NoError(c.t, err)
		ctx := c.Ctx.WithBlockHeight(c.Height() + 1).WithBlockTime(now).WithEventManager(sdk.NewEventManager())
		_, err = c.App.BeginBlocker(ctx)
		require.NoError(c.t, err)
		c.setCtx(ctx)
	}
}

// ToHeight moves to a height.
func (c *Chain) ToHeight(h int64) {
	c.t.Helper()
	require.LessOrEqual(c.t, c.Height(), h)
	c.NextBlock(h - c.Height())
}

// SkipTime makes the current block of a plain chain happen later.
func (c *Chain) SkipTime(d time.Duration) {
	require.False(c.t, c.live)
	c.setCtx(c.Ctx.WithBlockTime(c.Ctx.BlockTime().Add(d)))
}

// Tx runs messages as one transaction and returns their encoded responses.
func (c *Chain) Tx(msgs ...sdk.Msg) ([][]byte, error) {
	c.t.Helper()
	*c.txs++
	if c.live {
		return c.liveTx(msgs)
	}
	ctx, write := c.Ctx.CacheContext()
	// The bytes stand for the transaction, so that every one has its own hash.
	ctx = ctx.WithTxBytes([]byte(fmt.Sprintf("test transaction %d", *c.txs)))
	if c.GasLimit > 0 {
		ctx = ctx.WithGasMeter(storetypes.NewGasMeter(c.GasLimit))
	}
	var out [][]byte
	var events []abci.Event
	for _, msg := range msgs {
		c.oneSigner(msg)
		handler := c.App.MsgServiceRouter().Handler(msg)
		require.NotNil(c.t, handler, "no handler for %s", sdk.MsgTypeURL(msg))
		res, err := func() (res *sdk.Result, err error) {
			defer func() {
				if r := recover(); r != nil {
					if out, ok := r.(storetypes.ErrorOutOfGas); ok && c.GasLimit > 0 {
						err = sdkerrors.ErrOutOfGas.Wrap(out.Descriptor)
						return
					}
					c.t.Errorf("%s panicked: %v", sdk.MsgTypeURL(msg), r)
					err = fmt.Errorf("panic: %v", r)
				}
			}()
			return handler(ctx, msg)
		}()
		if err != nil {
			return nil, err
		}
		require.Len(c.t, res.MsgResponses, 1)
		out = append(out, res.MsgResponses[0].Value)
		events = append(events, res.Events...)
	}
	write()
	c.Events = events
	return out, nil
}

// oneSigner checks that the application knows who must sign the message.
func (c *Chain) oneSigner(msg sdk.Msg) [][]byte {
	signers, _, err := c.EncodingConfig.Marshaler.GetMsgV1Signers(msg)
	if err != nil {
		return nil // a malformed address: the module must refuse it itself
	}
	require.Len(c.t, signers, 1, "%s must have one signer", sdk.MsgTypeURL(msg))
	return signers
}

func (c *Chain) liveTx(msgs []sdk.Msg) ([][]byte, error) {
	var keys []cryptotypes.PrivKey
	var numbers, sequences []uint64
	seen := map[string]bool{}
	for _, msg := range msgs {
		for _, signer := range c.oneSigner(msg) {
			if seen[string(signer)] {
				continue
			}
			seen[string(signer)] = true
			account := c.App.Keepers.AccountKeeper.GetAccount(c.Ctx, signer)
			require.NotNil(c.t, account, "the signer has no account")
			for name := range actors {
				if a := newActor(name); bytes.Equal(a.Acc(), signer) {
					keys = append(keys, a.Priv)
				}
			}
			numbers = append(numbers, account.GetAccountNumber())
			sequences = append(sequences, account.GetSequence())
		}
	}
	require.Len(c.t, keys, len(numbers), "a signer is not a fixture account")
	tx, err := simtestutil.GenSignedMockTx(rand.New(rand.NewSource(int64(*c.txs))), c.EncodingConfig.TxConfig, msgs,
		sdk.NewCoins(sdk.NewInt64Coin(config.BondDenom, 1_000_000)), 20_000_000, c.id, numbers, sequences, keys...)
	require.NoError(c.t, err)
	raw, err := c.EncodingConfig.TxConfig.TxEncoder()(tx)
	require.NoError(c.t, err)
	res := c.block(c.Height()+1, c.Ctx.BlockTime().Add(5*time.Second), raw)[0]
	if res.Code != 0 {
		return nil, errorsmod.ABCIError(res.Codespace, res.Code, res.Log)
	}
	c.Events = res.Events
	var data sdk.TxMsgData
	require.NoError(c.t, proto.Unmarshal(res.Data, &data))
	var out [][]byte
	for _, r := range data.MsgResponses {
		out = append(out, r.Value)
	}
	return out, nil
}

// response is a pointer to a generated message R.
type response[R any] interface {
	*R
	proto.Message
}

// Try sends one message as a transaction.
//
//	res, err := Try[topics.MsgEnqueueResponse](c, msg)
func Try[R any, P response[R]](c *Chain, msg sdk.Msg) (*R, error) {
	c.t.Helper()
	out, err := c.Tx(msg)
	if err != nil {
		return nil, err
	}
	res := new(R)
	require.NoError(c.t, proto.Unmarshal(out[0], P(res)))
	return res, nil
}

// Must sends one message that has to succeed.
func Must[R any, P response[R]](c *Chain, msg sdk.Msg) *R {
	c.t.Helper()
	res, err := Try[R, P](c, msg)
	require.NoError(c.t, err, "%s", sdk.MsgTypeURL(msg))
	return res
}

// OK sends messages as one transaction that has to succeed.
func (c *Chain) OK(msgs ...sdk.Msg) {
	c.t.Helper()
	_, err := c.Tx(msgs...)
	require.NoError(c.t, err)
}

// Fails sends one message that has to be refused. want, when not nil, is the
// shared error class the refusal must have.
func (c *Chain) Fails(msg sdk.Msg, want error, why ...any) {
	c.t.Helper()
	_, err := c.Tx(msg)
	require.Error(c.t, err, why...)
	c.t.Logf("refused: %s", err)
	if want != nil {
		require.ErrorIs(c.t, err, want, why...)
	}
}

// Queries, answered by the application's query router.
func (c *Chain) Attestations() attestation.QueryClient {
	return attestation.NewQueryClient(c.QueryHelper)
}
func (c *Chain) Intents() intents.QueryClient       { return intents.NewQueryClient(c.QueryHelper) }
func (c *Chain) Topics() topics.QueryClient         { return topics.NewQueryClient(c.QueryHelper) }
func (c *Chain) Policies() policy.QueryClient       { return policy.NewQueryClient(c.QueryHelper) }
func (c *Chain) Collateral() collateral.QueryClient { return collateral.NewQueryClient(c.QueryHelper) }
func (c *Chain) Obligations() obligations.QueryClient {
	return obligations.NewQueryClient(c.QueryHelper)
}

// Balance is what an account holds in the bank.
func (c *Chain) Balance(a fmt.Stringer, denom string) int64 {
	c.t.Helper()
	res, err := banktypes.NewQueryClient(c.QueryHelper).Balance(c.Ctx, &banktypes.QueryBalanceRequest{Address: a.String(), Denom: denom})
	require.NoError(c.t, err)
	return res.Balance.Amount.Int64()
}

// Export returns the genesis state of every module.
func (c *Chain) Export() map[string]json.RawMessage {
	c.t.Helper()
	// ExportAppStateAndValidators reads the check state, not a fork's, and
	// exports the modules in parallel, which a fork's store does not survive.
	// So the module manager is asked directly, for one module at a time.
	field := reflect.ValueOf(c.App).Elem().FieldByName("mm")
	manager := reflect.NewAt(field.Type(), unsafe.Pointer(field.UnsafeAddr())).Elem().Interface().(*module.Manager)
	genesis := map[string]json.RawMessage{}
	for _, name := range manager.OrderExportGenesis {
		one, err := manager.ExportGenesisForModules(c.Ctx, c.EncodingConfig.Marshaler, []string{name})
		require.NoError(c.t, err)
		if state, ok := one[name]; ok {
			genesis[name] = state
		}
	}
	return genesis
}

// State returns the exported state of some modules, for comparing the state
// before and after something that must not change it.
func (c *Chain) State(modules ...string) map[string]string {
	c.t.Helper()
	all, out := c.Export(), map[string]string{}
	for _, m := range modules {
		require.Contains(c.t, all, m)
		out[m] = string(all[m])
	}
	return out
}

// Restart exports the chain and imports it into a fresh application at the
// next height. A live chain instead stops and opens its database again.
func (c *Chain) Restart() {
	c.t.Helper()
	if c.live {
		height, now := c.Height(), c.Ctx.BlockTime()
		c.boot(c.DB)
		require.Equal(c.t, height, c.App.LastBlockHeight())
		c.setCtx(c.App.NewContextLegacy(true, tmproto.Header{ChainID: c.id, Height: height, Time: now}))
		return
	}
	before := c.Export()
	c.importInto(before)
	after := c.Export()
	for _, m := range pledgewayModules {
		require.JSONEq(c.t, string(before[m]), string(after[m]), "%s changed across export and import", m)
	}
}

// Clone starts a second chain with this one's state and another chain ID.
func (c *Chain) Clone(id string) *Chain {
	c.t.Helper()
	d := c.On(c.t)
	d.id = id
	d.importInto(c.Export())
	return d
}

func (c *Chain) importInto(genesis map[string]json.RawMessage) {
	c.t.Helper()
	state, err := json.Marshal(genesis)
	require.NoError(c.t, err)
	height, now := c.Height()+1, c.Ctx.BlockTime().Add(5*time.Second)
	c.boot(dbm.NewMemDB())
	c.initChain(state, height, now)
}

// ImportFails imports an altered export into a fresh application, which has
// to refuse it. alter gets one module's exported state.
func (c *Chain) ImportFails(module string, alter func(state []byte) []byte) {
	c.t.Helper()
	genesis := c.Export()
	genesis[module] = alter(genesis[module])
	state, err := json.Marshal(genesis)
	require.NoError(c.t, err)
	d := c.On(c.t)
	d.boot(dbm.NewMemDB())
	err = func() (err error) {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("%v", r)
			}
		}()
		_, err = d.App.InitChain(&abci.RequestInitChain{
			ChainId: c.id, InitialHeight: c.Height() + 1, Time: c.Ctx.BlockTime(),
			ConsensusParams: simtestutil.DefaultConsensusParams, AppStateBytes: state,
		})
		return err
	}()
	require.Error(c.t, err, "the altered %s state was imported", module)
}

// EventsOf returns the events of a type from the last transaction.
func (c *Chain) EventsOf(kind string) []abci.Event {
	var out []abci.Event
	for _, e := range c.Events {
		if e.Type == kind {
			out = append(out, e)
		}
	}
	return out
}

// RequireEvent checks that the last transaction emitted one event of a type
// that carries the module version "1" and each of the values, under whatever
// attribute names.
func (c *Chain) RequireEvent(kind string, values ...string) {
	c.t.Helper()
	found := c.EventsOf(kind)
	require.Len(c.t, found, 1, "events named %s", kind)
	have := map[string]bool{}
	for _, a := range found[0].Attributes {
		have[a.Value] = true
	}
	for _, v := range append(values, "1") {
		require.True(c.t, have[v], "%s has no attribute with value %q: %v", kind, v, found[0].Attributes)
	}
}

// FreezeSends makes the bank refuse to send a denom, or allows it again. This
// is governance's own switch, so the failure is a real one.
func (c *Chain) FreezeSends(denom string, frozen bool) {
	c.t.Helper()
	c.OK(&banktypes.MsgSetSendEnabled{Authority: c.Gov(), SendEnabled: []*banktypes.SendEnabled{{Denom: denom, Enabled: !frozen}}})
}

// FailTransfers makes the bank keeper's own transfer to an account return an
// error, after everything a caller can check beforehand. It works in a live
// chain too. The function it returns ends it.
func (c *Chain) FailTransfers(to fmt.Stringer) (restore func()) {
	failing := true
	c.App.Keepers.BankKeeper.AppendSendRestriction(func(_ context.Context, _, dest sdk.AccAddress, _ sdk.Coins) (sdk.AccAddress, error) {
		if failing && dest.String() == to.String() {
			return nil, sdkerrors.ErrLogic.Wrap("the transfer failed")
		}
		return dest, nil
	})
	return func() { failing = false }
}

// BreakEscrow takes the escrow's money away behind the modules' backs, so
// that the bank transfer itself fails. The function it returns gives it back.
func (c *Chain) BreakEscrow(denom string) (restore func()) {
	c.t.Helper()
	bank, vault := c.App.Keepers.BankKeeper, newActor("thief").Acc()
	coins := sdk.NewCoins(bank.GetBalance(c.Ctx, c.Escrow(), denom))
	require.NoError(c.t, bank.SendCoins(c.Ctx, c.Escrow(), vault, coins))
	return func() { require.NoError(c.t, bank.SendCoins(c.Ctx, vault, c.Escrow(), coins)) }
}

// ---------------------------------------------------------------------------
// Signing bytes, written by hand from the rule in x/pledgeway/signing.go: the
// domain, a zero byte, then the fields in ascending order. Empty scalars,
// strings, bytes and lists are left out. Amounts and embedded messages are
// always written.

type wire struct{ b []byte }

func (w *wire) tag(field, kind int) { w.b = binary.AppendUvarint(w.b, uint64(field<<3|kind)) }

func (w *wire) raw(field int, v []byte) {
	w.tag(field, 2)
	w.b = append(binary.AppendUvarint(w.b, uint64(len(v))), v...)
}

func (w *wire) bytes(field int, v []byte) {
	if len(v) > 0 {
		w.raw(field, v)
	}
}

func (w *wire) str(field int, v string) { w.bytes(field, []byte(v)) }

func (w *wire) num(field int, v uint64) {
	if v != 0 {
		w.tag(field, 0)
		w.b = binary.AppendUvarint(w.b, v)
	}
}

func (w *wire) amount(field int, v sdkmath.Int) { w.raw(field, []byte(v.String())) }

func (w *wire) deadline(field int, d pledgeway.Deadline) {
	var in wire
	in.num(1, uint64(d.Height))
	in.num(2, uint64(d.UnixTime))
	w.raw(field, in.b)
}

func domain(name string, body []byte) []byte { return append(append([]byte(name), 0), body...) }

func sum(b []byte) []byte { h := sha256.Sum256(b); return h[:] }

// StatementBytes are what an issuer's key signs.
func StatementBytes(s attestation.Statement) []byte {
	var w wire
	w.str(1, s.ChainId)
	w.str(2, s.Audience)
	w.str(3, s.Schema)
	w.str(4, s.Subject)
	w.str(5, s.Issuer)
	w.str(6, s.KeyId)
	w.str(7, s.SourceRecordId)
	w.num(8, uint64(s.IssuedUnixTime))
	w.deadline(9, s.Expires)
	w.bytes(10, s.Claims)
	w.str(11, s.Corrects)
	return domain("pledge.attestation.v1.Statement", w.b)
}

// StatementID is the ID of a statement: the hash with no key ID.
func StatementID(s attestation.Statement) string {
	s.KeyId = ""
	return hex.EncodeToString(sum(StatementBytes(s)))
}

// IntentBytes are what a principal signs.
func IntentBytes(d intents.IntentDoc) []byte {
	var w wire
	w.str(1, d.ChainId)
	w.str(2, d.Type)
	w.num(3, uint64(d.TypeVersion))
	w.bytes(4, d.SchemaHash)
	w.str(5, d.Principal)
	w.str(6, d.Nonce)
	w.num(7, uint64(d.NotBeforeUnixTime))
	w.deadline(8, d.Deadline)
	w.str(9, d.Denom)
	w.amount(10, d.Quantity)
	w.bytes(11, d.Payload)
	for _, e := range d.Executors {
		w.str(12, e)
	}
	return domain("pledge.intents.v1.IntentDoc", w.b)
}

// IntentID is the hash of the signing bytes.
func IntentID(d intents.IntentDoc) string { return hex.EncodeToString(sum(IntentBytes(d))) }

// BuyerApprovalClaim encodes the claim of schema pledge.buyer_approval/1.
func BuyerApprovalClaim(a obligations.BuyerApproval) []byte {
	var w wire
	w.str(1, a.Obligation)
	w.bytes(2, a.Commitment)
	w.str(3, a.Supplier)
	w.str(4, a.SettlementDenom)
	w.amount(5, a.Face)
	w.amount(6, a.Advance)
	return w.b
}

// ReceiptClaim encodes the claim of schema pledge.cleared_receipt/1.
func ReceiptClaim(currency string, amount int64) []byte {
	var w wire
	w.str(1, currency)
	w.amount(2, sdkmath.NewInt(amount))
	return w.b
}

// ConversionClaim encodes the claim of schema pledge.conversion/1.
func ConversionClaim(r obligations.ConversionRecord) []byte {
	var w wire
	w.str(1, r.Currency)
	w.amount(2, r.CurrencyAmount)
	w.str(3, r.Denom)
	w.amount(4, r.DenomAmount)
	w.amount(5, r.Fee)
	return w.b
}

// FundPayload encodes the payload of an intent for obligations.fund.
func FundPayload(p obligations.FundPayload) []byte {
	var w wire
	w.str(1, p.Obligation)
	w.str(2, p.Vault)
	w.str(3, p.Reservation)
	w.str(4, p.Supplier)
	w.str(5, p.Denom)
	w.amount(6, p.Amount)
	w.str(7, p.Approval)
	return w.b
}

// GuaranteePayload encodes the payload of an intent for collateral.guarantee.
func GuaranteePayload(p collateral.GuaranteePayload) []byte {
	var w wire
	w.str(1, p.Reservation)
	w.str(2, p.ClaimId)
	w.str(3, p.Beneficiary)
	return w.b
}

// FillBody encodes the body of a command for intents.fill.
func FillBody(intentID, fillID string, quantity int64) []byte {
	var w wire
	w.str(1, intentID)
	w.str(2, fillID)
	w.amount(3, sdkmath.NewInt(quantity))
	return w.b
}

// CounterBody encodes the body of a command for topics.test.
func CounterBody(key, outcome string) []byte {
	var w wire
	w.str(1, key)
	w.str(2, outcome)
	return w.b
}

// Commitment is what a buyer approves: the hash of the terms bound to one
// obligation on one chain, as obligations.TermsBinding documents.
func Commitment(chainID, obligation string, t obligations.Terms) []byte {
	var in wire
	in.str(1, t.Supplier)
	in.str(2, t.Funder)
	in.str(3, t.Servicer)
	in.str(4, t.Resolver)
	in.str(5, t.BuyerIssuer)
	in.str(6, t.ServicerIssuer)
	in.str(7, t.Currency)
	in.amount(8, t.Face)
	in.str(9, t.SettlementDenom)
	in.amount(10, t.Advance)
	in.num(11, uint64(t.DueUnixTime))
	in.bytes(12, t.TermsHash)
	in.num(13, uint64(t.WaterfallVersion))
	for _, tier := range t.Waterfall {
		var w wire
		w.str(1, tier.Recipient)
		w.num(2, uint64(tier.Bps))
		w.amount(3, tier.Fixed)
		w.str(4, tier.Label)
		in.raw(14, w.b)
	}
	if t.SameUnit {
		in.num(15, 1)
	}
	var w wire
	w.str(1, chainID)
	w.str(2, obligation)
	w.raw(3, in.b)
	return sum(domain("pledge.obligations.v1.Terms", w.b))
}

// Key is an issuer's signing key.
type Key struct {
	ID   string
	Type attestation.KeyType
	Pub  []byte
	sign func([]byte) []byte
}

// NewKey makes the ed25519 key that belongs to an ID.
func NewKey(id string) Key {
	priv := ed25519.NewKeyFromSeed(sum([]byte("pledgeway issuer key " + id)))
	return Key{id, attestation.KeyType_KEY_TYPE_ED25519, priv.Public().(ed25519.PublicKey),
		func(b []byte) []byte { return ed25519.Sign(priv, b) }}
}

// NewSecpKey makes the secp256k1 key that belongs to an ID.
func NewSecpKey(id string) Key {
	priv := secp256k1.GenPrivKeyFromSecret([]byte("pledgeway issuer key " + id))
	return Key{id, attestation.KeyType_KEY_TYPE_SECP256K1, priv.PubKey().Bytes(), func(b []byte) []byte { return mustSign(priv, b) }}
}

// Record is the key as a message carries it.
func (k Key) Record() attestation.IssuerKey {
	return attestation.IssuerKey{KeyId: k.ID, Type: k.Type, PublicKey: k.Pub}
}

// mustSign returns the 64-byte low-s signature over the SHA-256 of b.
func mustSign(priv *secp256k1.PrivKey, b []byte) []byte {
	sig, err := priv.Sign(b)
	if err != nil {
		panic(err)
	}
	return sig
}

// SignStatement sets the statement's key ID and signs it.
func SignStatement(s attestation.Statement, k Key) (attestation.Statement, []byte) {
	s.KeyId = k.ID
	return s, k.sign(StatementBytes(s))
}

// SignedIntent is a message that relays a principal's signed intent.
func SignedIntent(submitter fmt.Stringer, principal Actor, doc intents.IntentDoc) *intents.MsgSubmitIntent {
	return &intents.MsgSubmitIntent{
		Submitter: submitter.String(), Doc: doc,
		PublicKey: principal.Priv.PubKey().Bytes(), Signature: mustSign(principal.Priv, IntentBytes(doc)),
	}
}

// ---------------------------------------------------------------------------
// R1, the shared receivable: face 100,000, advance 95,000.

const (
	Face    = 100_000
	Advance = 95_000

	SchemaApproval   = "pledge.buyer_approval/1"
	SchemaReceipt    = "pledge.cleared_receipt/1"
	SchemaConversion = "pledge.conversion/1"
	FundSchema       = `syntax = "proto3"; message FundPayload { string obligation = 1; string vault = 2; string reservation = 3; string supplier = 4; string denom = 5; string amount = 6; string approval = 7; }`
)

// R1 is the fixture and the IDs of its objects. NewR1 prepares everything up
// to an approved, reserved obligation with a topic. The methods do the rest.
type R1 struct {
	*Chain
	NS          string // "trade", owned by operator
	VaultNS     string // "fund", owned by funder
	Obligation  string
	Vault       string
	Reservation string
	Type        string
	Topic       string
	Issuer      string // the buyer's
	Servicer    string // the servicer's issuer ID
	BuyerKey    Key
	ServicerKey Key
	Terms       obligations.Terms
	Commitment  []byte
	SchemaHash  []byte
	Approval    string // attestation ID
	Intent      string // set by SubmitFunding
}

// Names returns a fixture with its names set and nothing on the chain.
func Names(c *Chain) *R1 {
	r := &R1{
		Chain: c, NS: "trade", VaultNS: "fund",
		Obligation: "trade/R1", Vault: "fund/main", Reservation: "fund/R1", Type: "trade/fund", Topic: "trade/payments",
		Issuer: "trade/buyer", Servicer: "trade/servicer",
		BuyerKey: NewKey("buyer-1"), ServicerKey: NewKey("servicer-1"),
		SchemaHash: sum([]byte(FundSchema)),
	}
	r.Terms = obligations.Terms{
		Supplier: c.Actor("supplier").String(), Funder: c.Actor("funder").String(),
		Servicer: c.Actor("servicer").String(), Resolver: c.Actor("resolver").String(),
		BuyerIssuer: r.Issuer, ServicerIssuer: r.Servicer,
		Currency: "USD", Face: sdkmath.NewInt(Face), SettlementDenom: Denom, Advance: sdkmath.NewInt(Advance),
		DueUnixTime: 1_810_000_000, TermsHash: sum([]byte("the private agreement")), WaterfallVersion: 1,
		Waterfall: []obligations.Tier{{Recipient: c.Actor("funder").String(), Fixed: sdkmath.ZeroInt(), Label: "funder"}},
		SameUnit:  true,
	}
	return r
}

// With returns the fixture on another view of the same chain, such as a fork
// or a subtest.
func (r *R1) With(c *Chain) *R1 {
	s := *r
	s.Chain = c
	return &s
}

// Claim runs one observable claim of a criterion as a subtest on the same
// chain. What it changes stays. It must not call Restart, because the new
// application would close with the subtest.
func (r *R1) Claim(t *testing.T, name string, f func(t *testing.T, r *R1)) {
	t.Helper()
	t.Run(name, func(t *testing.T) {
		s := r.With(r.On(t))
		defer func() {
			// In a live chain the subtest has moved the height.
			r.setCtx(s.Ctx)
			r.Events, r.Intent, r.Approval = s.Events, s.Intent, s.Approval
		}()
		f(t, s)
	})
}

// ForkR1 is Fork for the fixture.
func (r *R1) ForkR1(t *testing.T, name string, f func(t *testing.T, r *R1)) {
	t.Helper()
	r.Fork(t, name, func(t *testing.T, c *Chain) { f(t, r.With(c)) })
}

// NewR1 sets the fixture up.
func NewR1(c *Chain) *R1 {
	c.t.Helper()
	r := Names(c)
	r.NextBlock(1) // so that there is a height before everything
	r.SetupNamespaces()
	r.SetupIssuers()
	r.SetupVault()
	r.SetupType()
	r.SetupTopic()
	r.Commitment = r.Open(r.Obligation, r.Terms)
	r.Approval = r.Approve(r.Obligation, r.Terms, r.Commitment, "approval-R1")
	r.Reserve(r.Reservation, r.Obligation, Advance)
	return r
}

func (r *R1) SetupNamespaces() {
	r.t.Helper()
	r.OK(&policy.MsgCreateNamespace{Owner: r.Actor("operator").String(), Name: r.NS})
	r.OK(&policy.MsgCreateNamespace{Owner: r.Actor("funder").String(), Name: r.VaultNS})
}

// SetupIssuers registers the buyer and the servicer. Each may attest about
// anything in the namespace.
func (r *R1) SetupIssuers() {
	r.t.Helper()
	r.OK(r.RegisterIssuer(r.Issuer, "buyer", r.BuyerKey, []string{SchemaApproval}, []string{r.NS + "/*"}))
	r.OK(r.RegisterIssuer(r.Servicer, "servicer", r.ServicerKey, []string{SchemaReceipt, SchemaConversion}, []string{r.NS + "/*"}))
}

// RegisterIssuer is the message with which the operator adds an issuer.
func (r *R1) RegisterIssuer(id, admin string, key Key, schemas, subjects []string) *attestation.MsgRegisterIssuer {
	return &attestation.MsgRegisterIssuer{
		Signer: r.Actor("operator").String(),
		Issuer: attestation.Issuer{Id: id, Admin: r.Actor(admin).String(), Recovery: r.Actor("issuer-recovery").String(), Schemas: schemas, Subjects: subjects},
		Key:    key.Record(),
	}
}

// SetupVault opens the funder's vault, sets its rules and deposits the
// advance.
func (r *R1) SetupVault() {
	r.t.Helper()
	funder := r.Actor("funder").String()
	r.OK(&collateral.MsgCreateVault{
		Owner: funder, Id: r.Vault, Handlers: []string{"obligations.fund"}, Denoms: []string{Denom}, Backend: collateral.Backend_BACKEND_ESCROW,
	})
	r.OK(&policy.MsgSetRules{Signer: funder, Rules: r.VaultRules()})
	r.Deposit("deposit-1", Advance)
}

// VaultRules let the funder use the vault. The guardian may pause it, and two
// of three recovery members may loosen the rules after ten blocks.
func (r *R1) VaultRules() policy.Rules {
	return policy.Rules{
		Scope: r.Vault, Admin: r.Actor("funder").String(), Guardian: r.Actor("guardian").String(),
		Recovery:          []string{r.Actor("recovery1").String(), r.Actor("recovery2").String(), r.Actor("recovery3").String()},
		RecoveryThreshold: 2, RelaxationDelayBlocks: 10,
		Grants: []policy.Grant{{
			Principal: r.Actor("funder").String(), MaxAmount: sdkmath.ZeroInt(),
			Actions: []string{"collateral.consume", "collateral.withdraw", "collateral.reserve"},
		}},
		Reason: "fixture",
	}
}

func (r *R1) Deposit(operation string, amount int64) {
	r.t.Helper()
	r.OK(&collateral.MsgDeposit{Depositor: r.Actor("funder").String(), OperationId: operation, Vault: r.Vault, Amount: sdk.NewInt64Coin(Denom, amount)})
}

func (r *R1) Reserve(id, purpose string, amount int64) {
	r.t.Helper()
	r.OK(&collateral.MsgReserve{
		Signer: r.Actor("funder").String(), Id: id, Vault: r.Vault, Amount: sdk.NewInt64Coin(Denom, amount),
		Beneficiary: r.Actor("supplier").String(), Purpose: purpose, Handler: "obligations.fund", Expires: r.In(10_000),
	})
}

// SetupType publishes the funding intent type.
func (r *R1) SetupType() {
	r.t.Helper()
	res := Must[intents.MsgRegisterTypeResponse](r.Chain, &intents.MsgRegisterType{
		Publisher: r.Actor("operator").String(), Name: r.Type, Version: 1, Schema: FundSchema,
		Handler: "obligations.fund", FillRule: intents.FillRule_FILL_RULE_EXACT,
	})
	require.Equal(r.t, r.SchemaHash, res.SchemaHash)
}

// TopicSettings are those of the payments topic.
func (r *R1) TopicSettings() topics.Topic {
	return topics.Topic{
		Id: r.Topic, Visibility: topics.Visibility_VISIBILITY_PUBLIC,
		Publishers: []string{r.Actor("erp").String()}, Executors: []string{r.Actor("worker").String(), r.Actor("worker2").String()},
		Schemas: []string{"invoice/1"}, Handlers: []string{"intents.fill", "topics.test"}, Archive: "https://archive.example/payments",
	}
}

func (r *R1) SetupTopic() {
	r.t.Helper()
	r.OK(&topics.MsgCreateTopic{Owner: r.Actor("operator").String(), Topic: r.TopicSettings()})
}

// Open proposes an obligation and returns its commitment.
func (r *R1) Open(id string, terms obligations.Terms) []byte {
	r.t.Helper()
	return Must[obligations.MsgOpenObligationResponse](r.Chain, &obligations.MsgOpenObligation{
		Signer: r.Actor("servicer").String(), Id: id, Terms: terms,
	}).Commitment
}

// ApprovalStatement is the buyer's unsigned approval of an obligation.
func (r *R1) ApprovalStatement(obligation string, terms obligations.Terms, commitment []byte, source string) attestation.Statement {
	return attestation.Statement{
		ChainId: ChainID, Audience: r.NS, Schema: SchemaApproval, Subject: obligation, Issuer: r.Issuer,
		SourceRecordId: source, IssuedUnixTime: r.Unix(), Expires: r.In(10_000),
		Claims: BuyerApprovalClaim(obligations.BuyerApproval{
			Obligation: obligation, Commitment: commitment, Supplier: terms.Supplier,
			SettlementDenom: terms.SettlementDenom, Face: terms.Face, Advance: terms.Advance,
		}),
	}
}

// Attest signs a statement and relays it as the stranger. It returns the ID.
func (r *R1) Attest(s attestation.Statement, key Key) string {
	r.t.Helper()
	return Must[attestation.MsgSubmitAttestationResponse](r.Chain, r.Relay("stranger", s, key)).Id
}

// Relay is the message with which someone submits a statement signed by key.
func (r *R1) Relay(submitter string, s attestation.Statement, key Key) *attestation.MsgSubmitAttestation {
	s, sig := SignStatement(s, key)
	return &attestation.MsgSubmitAttestation{Submitter: r.Actor(submitter).String(), Statement: s, Signature: sig}
}

// Approve has the buyer sign an approval and links it to the obligation.
func (r *R1) Approve(obligation string, terms obligations.Terms, commitment []byte, source string) string {
	r.t.Helper()
	id := r.Attest(r.ApprovalStatement(obligation, terms, commitment, source), r.BuyerKey)
	r.OK(&obligations.MsgApprove{Signer: r.Actor("stranger").String(), Obligation: obligation, AttestationId: id})
	return id
}

// ReceiptStatement is the servicer's unsigned statement that money cleared.
func (r *R1) ReceiptStatement(source string, amount int64) attestation.Statement {
	return attestation.Statement{
		ChainId: ChainID, Audience: r.NS, Schema: SchemaReceipt, Subject: r.Obligation, Issuer: r.Servicer,
		SourceRecordId: source, IssuedUnixTime: r.Unix(), Claims: ReceiptClaim("USD", amount),
	}
}

// Collect attests a cleared receipt and allocates all of it to R1. It returns
// the attestation ID.
func (r *R1) Collect(source string, amount int64) string {
	r.t.Helper()
	id := r.Attest(r.ReceiptStatement(source, amount), r.ServicerKey)
	r.OK(r.CollectMsg("collect-"+source, id, obligations.Allocation{Obligation: r.Obligation, Amount: sdkmath.NewInt(amount), SettlementAmount: sdkmath.ZeroInt()}))
	return id
}

// CollectMsg is the servicer's message that allocates a receipt.
func (r *R1) CollectMsg(operation, receipt string, allocations ...obligations.Allocation) *obligations.MsgRecordCollection {
	return &obligations.MsgRecordCollection{Servicer: r.Actor("servicer").String(), OperationId: operation, AttestationId: receipt, Allocations: allocations}
}

// FundDoc is the funder's unsigned intent to pay the advance.
func (r *R1) FundDoc(nonce string) intents.IntentDoc {
	return intents.IntentDoc{
		ChainId: ChainID, Type: r.Type, TypeVersion: 1, SchemaHash: r.SchemaHash,
		Principal: r.Actor("funder").String(), Nonce: nonce, Deadline: r.In(1_000),
		Denom: Denom, Quantity: sdkmath.NewInt(Advance),
		Payload: FundPayload(obligations.FundPayload{
			Obligation: r.Obligation, Vault: r.Vault, Reservation: r.Reservation, Supplier: r.Terms.Supplier,
			Denom: Denom, Amount: sdkmath.NewInt(Advance), Approval: r.Approval,
		}),
	}
}

// SubmitFunding relays the funder's signed intent through the ERP.
func (r *R1) SubmitFunding(nonce string) string {
	r.t.Helper()
	res := Must[intents.MsgSubmitIntentResponse](r.Chain, SignedIntent(r.Actor("erp"), r.Actor("funder"), r.FundDoc(nonce)))
	r.Intent = res.IntentId
	return res.IntentId
}

// FillCommand is the ERP's message that queues the funding.
func (r *R1) FillCommand(command, fill string) *topics.MsgEnqueue {
	return &topics.MsgEnqueue{
		Publisher: r.Actor("erp").String(), Topic: r.Topic, CommandId: command, Handler: "intents.fill", HandlerVersion: 1,
		Body: FillBody(r.Intent, fill, Advance), Deadline: r.In(500),
	}
}

// Enqueue queues the funding under a command ID and a fill ID.
func (r *R1) Enqueue(command, fill string) uint64 {
	r.t.Helper()
	return Must[topics.MsgEnqueueResponse](r.Chain, r.FillCommand(command, fill)).Sequence
}

// Execute has the worker run a command and returns what became of it.
func (r *R1) Execute(command string) topics.Command {
	r.t.Helper()
	return Must[topics.MsgExecuteResponse](r.Chain, r.ExecuteMsg("worker", command)).Command
}

func (r *R1) ExecuteMsg(executor, command string) *topics.MsgExecute {
	return &topics.MsgExecute{Executor: r.Actor(executor).String(), Topic: r.Topic, CommandId: command}
}

// Fund does everything from the signed intent to the paid supplier.
func (r *R1) Fund() topics.Command {
	r.t.Helper()
	r.SubmitFunding("fund-R1")
	r.Enqueue("pay-R1", "fill-R1")
	r.NextBlock(1)
	cmd := r.Execute("pay-R1")
	require.Equal(r.t, topics.CommandState_COMMAND_STATE_SUCCEEDED, cmd.State, "%s %v", cmd.Reason, cmd.LastAttempt)
	return cmd
}

// Command reads a command.
func (r *R1) Command(id string) topics.Command {
	r.t.Helper()
	res, err := r.Topics().Command(r.Ctx, &topics.QueryCommandRequest{Topic: r.Topic, CommandId: id})
	require.NoError(r.t, err)
	return res.Command
}

// GetIntent reads the funding intent.
func (r *R1) GetIntent() intents.QueryIntentResponse {
	r.t.Helper()
	res, err := r.Intents().Intent(r.Ctx, &intents.QueryIntentRequest{Id: r.Intent})
	require.NoError(r.t, err)
	return *res
}

// GetObligation reads an obligation.
func (r *R1) GetObligation(id string) obligations.Obligation {
	r.t.Helper()
	res, err := r.Obligations().Obligation(r.Ctx, &obligations.QueryObligationRequest{Id: id})
	require.NoError(r.t, err)
	return res.Obligation
}

// GetReservation reads a reservation.
func (r *R1) GetReservation(id string) collateral.Reservation {
	r.t.Helper()
	res, err := r.Chain.Collateral().Reservation(r.Ctx, &collateral.QueryReservationRequest{Id: id})
	require.NoError(r.t, err)
	return res.Reservation
}

// GetAvailable reads a ledger of the vault: available, credited, reserved.
func (r *R1) GetAvailable() [3]int64 {
	r.t.Helper()
	res, err := r.Chain.Collateral().Available(r.Ctx, &collateral.QueryAvailableRequest{Vault: r.Vault, Denom: Denom})
	require.NoError(r.t, err)
	return [3]int64{res.Available.Int64(), res.Credited.Int64(), res.Reserved.Int64()}
}

// Journal reads R1's whole journal.
func (r *R1) Journal() []obligations.JournalEntry {
	r.t.Helper()
	res, err := r.Obligations().Journal(r.Ctx, &obligations.QueryJournalRequest{Obligation: r.Obligation})
	require.NoError(r.t, err)
	return res.Entries
}

// Exceptions reads R1's exceptions.
func (r *R1) Exceptions() []obligations.Exception {
	r.t.Helper()
	res, err := r.Obligations().Exceptions(r.Ctx, &obligations.QueryExceptionsRequest{Obligation: r.Obligation})
	require.NoError(r.t, err)
	return res.Exceptions
}

// RequireUnpaid checks that nobody was paid and that everything still stands
// as before the payment.
func (r *R1) RequireUnpaid() {
	r.t.Helper()
	require.Zero(r.t, r.Balance(r.Actor("supplier"), Denom), "supplier balance")
	require.EqualValues(r.t, Advance, r.Balance(r.Escrow(), Denom), "escrow balance")
	require.Equal(r.t, [3]int64{0, Advance, Advance}, r.GetAvailable(), "vault ledger")
	res := r.GetReservation(r.Reservation)
	require.Equal(r.t, collateral.ReservationState_RESERVATION_STATE_ACTIVE, res.State)
	require.EqualValues(r.t, Advance, res.Remaining.Int64())
	r.requireUnfunded()
	if r.Intent != "" {
		in := r.GetIntent()
		require.EqualValues(r.t, Advance, in.Intent.Remaining.Int64(), "remaining capacity")
		require.Empty(r.t, in.Fills)
	}
}

// requireUnfunded checks that R1 is approved, or that its approval no longer
// holds. The specs do not say what state a withdrawn approval leaves.
func (r *R1) requireUnfunded() {
	r.t.Helper()
	state := r.GetObligation(r.Obligation).State
	res, err := r.Attestations().VerifyAt(r.Ctx, &attestation.QueryVerifyAtRequest{Id: r.Approval, Height: r.Height()})
	require.NoError(r.t, err)
	if !res.Verification.Valid && state == obligations.ObligationState_OBLIGATION_STATE_PROPOSED {
		return
	}
	require.Equal(r.t, obligations.ObligationState_OBLIGATION_STATE_APPROVED, state)
}

// RequirePaidOnce checks that the supplier has one advance and that every
// ledger agrees.
func (r *R1) RequirePaidOnce() {
	r.t.Helper()
	require.EqualValues(r.t, Advance, r.Balance(r.Actor("supplier"), Denom), "supplier balance")
	require.Zero(r.t, r.Balance(r.Escrow(), Denom), "escrow balance")
	require.Equal(r.t, [3]int64{0, 0, 0}, r.GetAvailable(), "vault ledger")
	res := r.GetReservation(r.Reservation)
	require.Equal(r.t, collateral.ReservationState_RESERVATION_STATE_CONSUMED, res.State)
	require.Zero(r.t, res.Remaining.Int64())
	in := r.GetIntent()
	require.Equal(r.t, intents.IntentState_INTENT_STATE_FILLED, in.Intent.State)
	require.Zero(r.t, in.Intent.Remaining.Int64())
	require.Len(r.t, in.Fills, 1)
	funded := 0
	for _, e := range r.Journal() {
		if e.Kind == obligations.EntryKind_ENTRY_KIND_FUNDED {
			funded++
			require.EqualValues(r.t, Advance, e.Amount.Int64())
		}
	}
	require.Equal(r.t, 1, funded, "funding entries in the journal")
}
