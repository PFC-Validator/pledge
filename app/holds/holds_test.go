// Package holds_test tries every way to spend funds that x/collateral holds in
// their owner's account, in the whole application.
package holds_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"cosmossdk.io/log/v2"
	"cosmossdk.io/math"
	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	abci "github.com/cometbft/cometbft/abci/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/client"
	"github.com/cosmos/cosmos-sdk/codec"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/cosmos/cosmos-sdk/x/authz"
	bankkeeper "github.com/cosmos/cosmos-sdk/x/bank/keeper"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/cosmos/gogoproto/proto"
	transfertypes "github.com/cosmos/ibc-go/v11/modules/apps/transfer/types"
	ibckeeper "github.com/cosmos/ibc-go/v11/modules/core/keeper"
	ibctesting "github.com/cosmos/ibc-go/v11/testing"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/app"
	"github.com/terra-money/core/v2/app/config"
	collateralkeeper "github.com/terra-money/core/v2/x/collateral/keeper"
	collateral "github.com/terra-money/core/v2/x/collateral/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	policy "github.com/terra-money/core/v2/x/policy/types"
)

const (
	owner = iota + 1
	other
)

type ibcApp struct {
	*app.TerraApp
	db   dbm.DB
	home string
}

func (a *ibcApp) GetBaseApp() *baseapp.BaseApp    { return a.BaseApp }
func (a *ibcApp) GetIBCKeeper() *ibckeeper.Keeper { return a.Keepers.IBCKeeper }
func (a *ibcApp) GetTxConfig() client.TxConfig    { return app.MakeEncodingConfig().TxConfig }
func (a *ibcApp) AppCodec() codec.Codec           { return a.GetAppCodec() }

func open(db dbm.DB, home, chainID string) *app.TerraApp {
	return app.NewTerraApp(log.NewNopLogger(), db, nil, true, nil, home, 0,
		app.MakeEncodingConfig(), simtestutil.EmptyAppOptions{}, wasmtypes.DefaultNodeConfig(), baseapp.SetChainID(chainID))
}

type chain struct {
	*ibctesting.TestChain
	t    *testing.T
	path *ibctesting.Path
	unit string
}

func newChain(t *testing.T) *chain {
	sdk.GetConfig().SetBech32PrefixForAccount(config.AccountAddressPrefix, config.AccountAddressPrefix+"pub")
	coord := ibctesting.NewCustomAppCoordinator(t, 0, nil)
	start := func(id string) *ibctesting.TestChain {
		c := ibctesting.NewCustomAppTestChain(t, coord, id, func() (ibctesting.TestingApp, map[string]json.RawMessage) {
			a := &ibcApp{db: dbm.NewMemDB(), home: t.TempDir()}
			require.NoError(t, os.MkdirAll(filepath.Join(a.home, "data"), 0o755))
			a.TerraApp = open(a.db, a.home, id)
			t.Cleanup(func() { require.NoError(t, a.Close()) })
			return a, a.DefaultGenesis()
		})
		coord.Chains[id] = c
		return c
	}
	a, b := start("Pledgeway-1"), start("Pledgeway-2")
	c := &chain{t: t, TestChain: a, path: ibctesting.NewTransferPath(a, b), unit: sdk.DefaultBondDenom}
	c.path.Setup()
	params := collateral.DefaultParams()
	params.HoldDenoms = []string{c.unit}
	_, err := collateralkeeper.NewMsgServerImpl(c.app().Keepers.CollateralKeeper).UpdateParams(c.GetContext(),
		&collateral.MsgUpdateParams{Authority: authtypes.NewModuleAddress(govtypes.ModuleName).String(), Params: params})
	require.NoError(t, err)
	c.NextBlock()
	return c
}

func (c *chain) app() *ibcApp              { return c.App.(*ibcApp) }
func (c *chain) addr(i int) sdk.AccAddress { return c.SenderAccounts[i].SenderAccount.GetAddress() }
func (c *chain) coin(n math.Int) sdk.Coin  { return sdk.NewCoin(c.unit, n) }

// try sends a signed transaction in a block, and checks the module's books.
func (c *chain) try(i int, msgs ...sdk.Msg) (*abci.ExecTxResult, error) {
	c.t.Helper()
	// The number of a failed transaction is used up too.
	s := c.SenderAccounts[i]
	require.NoError(c.t, s.SenderAccount.SetSequence(c.app().Keepers.AccountKeeper.GetAccount(c.GetContext(), s.SenderAccount.GetAddress()).GetSequence()))
	res, err := c.SendMsgsWithSender(s, msgs...)
	msg, broken := c.app().Keepers.CollateralKeeper.Invariant(c.GetContext())
	require.False(c.t, broken, msg)
	return res, err
}

func (c *chain) do(i int, into proto.Message, msgs ...sdk.Msg) {
	c.t.Helper()
	res, err := c.try(i, msgs...)
	require.NoError(c.t, err)
	if into != nil {
		var data sdk.TxMsgData
		require.NoError(c.t, proto.Unmarshal(res.Data, &data))
		require.NoError(c.t, proto.Unmarshal(data.MsgResponses[0].Value, into))
	}
}

// free is what the bank's own query says an account can spend.
func (c *chain) free(a sdk.AccAddress) math.Int {
	c.t.Helper()
	bank := bankkeeper.NewQuerier(&c.app().Keepers.BankKeeper.BaseKeeper)
	res, err := bank.SpendableBalanceByDenom(c.GetContext(), &banktypes.QuerySpendableBalanceByDenomRequest{Address: a.String(), Denom: c.unit})
	require.NoError(c.t, err)
	return res.Balance.Amount
}

func (c *chain) has(a sdk.AccAddress) math.Int {
	return c.app().Keepers.BankKeeper.GetBalance(c.GetContext(), a, c.unit).Amount
}

// restart opens a new process on the database and a copy of the home, because
// the old virtual machine keeps a lock on the original.
func (c *chain) restart() {
	c.t.Helper()
	c.NextBlock()
	a := c.app()
	require.NoError(c.t, a.Close())
	home := c.t.TempDir()
	require.NoError(c.t, os.CopyFS(home, os.DirFS(a.home)))
	a.home, a.TerraApp = home, open(a.db, home, c.ChainID)
	c.NextBlock()
}

func (c *chain) deposit(who sdk.AccAddress, vault, id string, amount int64) []sdk.Msg {
	return []sdk.Msg{
		&collateral.MsgCreateVault{Owner: who.String(), Id: vault, Handlers: []string{"obligations.fund"}, Denoms: []string{c.unit}, Backend: collateral.Backend_BACKEND_HOLD},
		&collateral.MsgDeposit{Depositor: who.String(), OperationId: id, Vault: vault, Amount: c.coin(math.NewInt(amount))},
	}
}

func (c *chain) transfer(from sdk.AccAddress, amount math.Int) sdk.Msg {
	return transfertypes.NewMsgTransfer("transfer", c.path.EndpointA.ChannelID, c.coin(amount), from.String(), c.addr(other).String(),
		c.path.EndpointB.Chain.GetTimeoutHeight(), 0, "")
}

func TestHeldFundsCannotLeaveTheAccount(t *testing.T) {
	c := newChain(t)
	who, to := c.addr(owner), c.addr(other)
	validator, err := sdk.ValAddressFromHex(c.Vals.Validators[0].Address.String())
	require.NoError(t, err)

	// Two holds of 1000 on one account that can spend 1000 more.
	c.do(owner, nil, &policy.MsgCreateNamespace{Owner: who.String(), Name: "desk"})
	c.do(owner, nil, append(c.deposit(who, "desk/one", "d1", 1_000), c.deposit(who, "desk/two", "d2", 1_000)...)...)
	c.do(owner, nil, &banktypes.MsgSend{FromAddress: who.String(), ToAddress: to.String(), Amount: sdk.NewCoins(c.coin(c.free(who).SubRaw(1_000)))})
	require.Equal(t, "1000", c.free(who).String())
	require.Equal(t, "3000", c.has(who).String())
	reserve := func(id, vault string) sdk.Msg {
		return &collateral.MsgReserve{Signer: who.String(), Id: id, Vault: vault, Amount: c.coin(math.NewInt(1_000)), Beneficiary: to.String(),
			Purpose: "desk/invoice", Handler: "obligations.fund", Expires: pledgeway.Deadline{Height: c.GetContext().BlockHeight() + 1_000}}
	}
	c.do(owner, nil, reserve("desk/r1", "desk/one"), reserve("desk/r2", "desk/two"))

	code, err := os.ReadFile("../../x/dispatch/keeper/testdata/origin.wasm")
	require.NoError(t, err)
	var stored wasmtypes.MsgStoreCodeResponse
	c.do(other, &stored, &wasmtypes.MsgStoreCode{Sender: to.String(), WASMByteCode: code})
	var contract wasmtypes.MsgInstantiateContractResponse
	c.do(other, &contract, &wasmtypes.MsgInstantiateContract{Sender: to.String(), Admin: to.String(), CodeID: stored.CodeID, Label: "holder",
		Msg: []byte(`{"sender":"x","funds":[]}`)})
	holder := sdk.MustAccAddressFromBech32(contract.Address)
	emit := func(msg any) error {
		raw, err := json.Marshal(map[string]any{"send": msg})
		require.NoError(t, err)
		_, err = c.try(other, &wasmtypes.MsgExecuteContract{Sender: to.String(), Contract: contract.Address, Msg: raw})
		return err
	}
	wrap := func(m sdk.Msg) any {
		raw, err := proto.Marshal(m)
		require.NoError(t, err)
		return map[string]any{"any": map[string]any{"type_url": sdk.MsgTypeURL(m), "value": raw}}
	}
	coins := func(n math.Int) []map[string]string {
		return []map[string]string{{"denom": c.unit, "amount": n.String()}}
	}

	// The contract holds 1000 of its own 2000 as well.
	c.do(other, nil, &banktypes.MsgSend{FromAddress: to.String(), ToAddress: contract.Address, Amount: sdk.NewCoins(c.coin(math.NewInt(2_000)))})
	require.NoError(t, emit(wrap(&policy.MsgCreateNamespace{Owner: contract.Address, Name: "robot"})))
	for _, m := range c.deposit(holder, "robot/vault", "d1", 1_000) {
		require.NoError(t, emit(wrap(m)))
	}
	require.Equal(t, "1000", c.free(holder).String())

	expires := c.GetContext().BlockTime().Add(24 * time.Hour)
	grant, err := authz.NewMsgGrant(who, to, authz.NewGenericAuthorization(sdk.MsgTypeURL(&banktypes.MsgSend{})), &expires)
	require.NoError(t, err)
	c.do(owner, nil, grant)

	send := func(n math.Int) *banktypes.MsgSend {
		return &banktypes.MsgSend{FromAddress: who.String(), ToAddress: to.String(), Amount: sdk.NewCoins(c.coin(n))}
	}
	by := func(i int, m func(math.Int) sdk.Msg) func(math.Int) error {
		return func(n math.Int) error { _, err := c.try(i, m(n)); return err }
	}
	paths := []struct {
		name string
		from sdk.AccAddress
		do   func(math.Int) error
	}{
		{"send", who, by(owner, func(n math.Int) sdk.Msg { return send(n) })},
		{"multi-send", who, by(owner, func(n math.Int) sdk.Msg {
			return &banktypes.MsgMultiSend{Inputs: []banktypes.Input{{Address: who.String(), Coins: sdk.NewCoins(c.coin(n))}}, Outputs: []banktypes.Output{
				{Address: to.String(), Coins: sdk.NewCoins(c.coin(n.SubRaw(1)))}, {Address: contract.Address, Coins: sdk.NewCoins(c.coin(math.OneInt()))}}}
		})},
		{"delegation", who, by(owner, func(n math.Int) sdk.Msg {
			return stakingtypes.NewMsgDelegate(who.String(), validator.String(), c.coin(n))
		})},
		{"ICS-20 transfer", who, by(owner, func(n math.Int) sdk.Msg { return c.transfer(who, n) })},
		{"authz", who, by(other, func(n math.Int) sdk.Msg { m := authz.NewMsgExec(to, []sdk.Msg{send(n)}); return &m })},
		{"funds to a contract", who, by(owner, func(n math.Int) sdk.Msg {
			return &wasmtypes.MsgExecuteContract{Sender: who.String(), Contract: contract.Address, Funds: sdk.NewCoins(c.coin(n)), Msg: []byte(`{"unjam":{}}`)}
		})},
		{"fee", who, func(n math.Int) error { return c.fee(owner, n) }},
		{"contract bank send", holder, func(n math.Int) error {
			return emit(map[string]any{"bank": map[string]any{"send": map[string]any{"to_address": to.String(), "amount": coins(n)}}})
		}},
		{"contract delegation", holder, func(n math.Int) error {
			return emit(map[string]any{"staking": map[string]any{"delegate": map[string]any{"validator": validator.String(), "amount": coins(n)[0]}}})
		}},
		{"contract ICS-20 transfer", holder, func(n math.Int) error { return emit(wrap(c.transfer(holder, n))) }},
	}
	attempt := func(when string, last bool) {
		for _, p := range paths {
			t.Run(when+"/"+p.name, func(t *testing.T) {
				free, has := c.free(p.from), c.has(p.from)
				require.Error(t, p.do(free.AddRaw(1)))
				require.Equal(t, free, c.free(p.from))
				require.Equal(t, has, c.has(p.from))
				if last {
					// The path itself works.
					require.NoError(t, p.do(math.NewInt(10)))
					require.Equal(t, free.SubRaw(10).String(), c.free(p.from).String())
				}
			})
		}
	}
	attempt("two holds", false)
	c.do(owner, nil, &collateral.MsgRelease{Owner: who.String(), Reservation: "desk/r1"},
		&collateral.MsgWithdraw{Signer: who.String(), OperationId: "w1", Vault: "desk/one", Amount: c.coin(math.NewInt(1_000)), Recipient: who.String()})
	require.Equal(t, "2000", c.free(who).String())
	attempt("one released", false)
	c.restart()
	require.Equal(t, "2000", c.free(who).String())
	require.Equal(t, "3000", c.has(who).String())
	require.Equal(t, "1000", c.free(holder).String())
	attempt("after a restart", true)
}

// fee sends a transaction that moves nothing and offers a fee, which the test
// chain cannot do by itself.
func (c *chain) fee(i int, amount math.Int) error {
	txs := c.TxConfig
	defer func() { c.TxConfig = txs }()
	c.TxConfig = withFee{txs, sdk.NewCoins(c.coin(amount))}
	who := c.addr(i).String()
	_, err := c.try(i, &banktypes.MsgSend{FromAddress: who, ToAddress: who, Amount: sdk.NewCoins(c.coin(math.OneInt()))})
	return err
}

type withFee struct {
	client.TxConfig
	fee sdk.Coins
}

func (w withFee) NewTxBuilder() client.TxBuilder { return feeBuilder{w.TxConfig.NewTxBuilder(), w.fee} }

type feeBuilder struct {
	client.TxBuilder
	fee sdk.Coins
}

func (b feeBuilder) SetFeeAmount(sdk.Coins) { b.TxBuilder.SetFeeAmount(b.fee) }

// The bank asks for holds before every debit. Only an account that has some
// pays for the answer.
func TestAccountsWithoutHoldsPayNoGas(t *testing.T) {
	c := newChain(t)
	who, to := c.addr(owner), c.addr(other)
	c.do(owner, nil, &policy.MsgCreateNamespace{Owner: who.String(), Name: "desk"})
	c.do(owner, nil, c.deposit(who, "desk/one", "d1", 1_000)...)
	gas := func(look func(sdk.Context)) uint64 {
		meter := storetypes.NewInfiniteGasMeter()
		look(c.GetContext().WithGasMeter(meter))
		return meter.GasConsumed()
	}
	k := c.app().Keepers
	for a, held := range map[string]bool{who.String(): true, to.String(): false} {
		address := sdk.MustAccAddressFromBech32(a)
		plain := gas(func(ctx sdk.Context) { k.AccountKeeper.GetAccount(ctx, address) })
		asked := gas(func(ctx sdk.Context) { k.BankKeeper.LockedCoins(ctx, address) })
		require.Equal(t, held, asked > plain, "%d against %d", asked, plain)
		require.False(t, asked < plain)
	}
}
