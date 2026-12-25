package pledgeway_test

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"

	"cosmossdk.io/log/v2"
	sdkmath "cosmossdk.io/math"
	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	tmproto "github.com/cometbft/cometbft/proto/tendermint/types"
	"github.com/cosmos/cosmos-sdk/baseapp"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"

	terra_app "github.com/terra-money/core/v2/app"
	collateral "github.com/terra-money/core/v2/x/collateral/types"
	dispatch "github.com/terra-money/core/v2/x/dispatch/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	policy "github.com/terra-money/core/v2/x/policy/types"
	topics "github.com/terra-money/core/v2/x/topics/types"
)

const (
	dispatchQueue = "fund/calls"
	counterWasm   = "../../integration-tests/src/contracts/counter.wasm"
	originWasm    = "../../x/dispatch/keeper/testdata/origin.wasm"
)

func (c *Chain) deploy(file string, init any) string {
	c.t.Helper()
	code, err := os.ReadFile(file)
	require.NoError(c.t, err)
	funder := c.Actor("funder").String()
	id := Must[wasmtypes.MsgStoreCodeResponse](c, &wasmtypes.MsgStoreCode{Sender: funder, WASMByteCode: code}).CodeID
	msg, err := json.Marshal(init)
	require.NoError(c.t, err)
	return Must[wasmtypes.MsgInstantiateContractResponse](c, &wasmtypes.MsgInstantiateContract{
		Sender: funder, Admin: funder, CodeID: id, Label: "test", Msg: msg,
	}).Address
}

// emit has the origin contract send a message.
func (c *Chain) emit(contract string, m proto.Message) error {
	value, err := proto.Marshal(m)
	require.NoError(c.t, err)
	msg, err := json.Marshal(map[string]any{"send": map[string]any{"any": map[string]any{"type_url": "/" + proto.MessageName(m), "value": value}}})
	require.NoError(c.t, err)
	_, err = c.Tx(&wasmtypes.MsgExecuteContract{Sender: c.Actor("stranger").String(), Contract: contract, Msg: msg})
	return err
}

func (c *Chain) contractState(contract, key string) string {
	return string(c.App.Keepers.WasmKeeper.QueryRaw(c.Ctx, sdk.MustAccAddressFromBech32(contract), []byte(key)))
}

// reboot starts a live chain's application again over the same database and a
// copy of its home, where a node keeps its contracts' code. The old VM holds a
// lock on the original until the process ends. Chain.Restart gives the
// application an empty home instead.
func (c *Chain) reboot(old string) (home string) {
	c.t.Helper()
	home = c.t.TempDir()
	require.NoError(c.t, os.CopyFS(home, os.DirFS(old)))
	height, now := c.Height(), c.Ctx.BlockTime()
	require.NoError(c.t, c.App.Close())
	c.App = terra_app.NewTerraApp(log.NewNopLogger(), c.DB, nil, true, map[int64]bool{}, home, 0,
		c.EncodingConfig, simtestutil.EmptyAppOptions{}, wasmtypes.DefaultNodeConfig(), baseapp.SetChainID(c.id))
	require.Equal(c.t, height, c.App.LastBlockHeight())
	c.setCtx(c.App.NewContextLegacy(true, tmproto.Header{ChainID: c.id, Height: height, Time: now}))
	return home
}

func (c *Chain) calls() dispatch.QueryClient { return dispatch.NewQueryClient(c.QueryHelper) }

func (c *Chain) runCommand(id string) topics.Command {
	c.t.Helper()
	return Must[topics.MsgExecuteResponse](c, &topics.MsgExecute{Executor: c.Actor("worker").String(), Topic: dispatchQueue, CommandId: id}).Command
}

func (c *Chain) callOf(origin string) dispatch.Call {
	c.t.Helper()
	res, err := c.calls().Calls(c.Ctx, &dispatch.QueryCallsRequest{Origin: origin})
	require.NoError(c.t, err)
	require.Len(c.t, res.Calls, 1)
	return res.Calls[0]
}

// TestDispatch sends one call each way in the whole application: an account
// calls a contract, and a contract reserves collateral and hears back. It runs
// once with an export and import in the middle, and once in signed blocks with
// a node restart in the middle.
func TestDispatch(t *testing.T) {
	for name, start := range map[string]func(testing.TB, ...Option) *Chain{"export": New, "live": NewLive} {
		t.Run(name, func(t *testing.T) {
			c := start(t)
			restart := c.Restart
			if c.live {
				home := t.TempDir()
				restart = func() { home = c.reboot(home) }
				restart()
			}
			c.NextBlock(1)
			funder, worker := c.Actor("funder").String(), c.Actor("worker").String()
			counter := c.deploy(counterWasm, map[string]int{"count": 0})
			origin := c.deploy(originWasm, json.RawMessage(fmt.Sprintf(`{"sender":"%s","funds":[]}`, dispatch.Replier())))

			c.OK(&policy.MsgCreateNamespace{Owner: funder, Name: "fund"})
			c.OK(&collateral.MsgCreateVault{Owner: funder, Id: "fund/main", Handlers: []string{"obligations.fund"}, Denoms: []string{Denom}, Backend: collateral.Backend_BACKEND_ESCROW})
			c.OK(&policy.MsgSetRules{Signer: funder, Rules: policy.Rules{
				Scope: "fund/main", Admin: funder, Guardian: c.Actor("guardian").String(),
				Recovery: []string{c.Actor("recovery1").String()}, RecoveryThreshold: 1, RelaxationDelayBlocks: 10,
				Grants: []policy.Grant{{Principal: origin, MaxAmount: sdkmath.NewInt(500), Actions: []string{"collateral.reserve"}}},
				Reason: "test",
			}})
			c.OK(&collateral.MsgDeposit{Depositor: funder, OperationId: "deposit", Vault: "fund/main", Amount: sdk.NewInt64Coin(Denom, 1_000)})
			c.OK(&topics.MsgCreateTopic{Owner: funder, Topic: topics.Topic{
				Id: dispatchQueue, Visibility: topics.Visibility_VISIBILITY_PUBLIC,
				Publishers: []string{funder, origin, dispatch.Replier().String()}, Executors: []string{worker},
				Schemas: []string{"none/1"}, Handlers: []string{dispatch.HandlerCall, dispatch.HandlerReply},
			}})
			limits := func(b dispatch.Binding) *dispatch.MsgRegisterBinding {
				b.ChainId, b.Topic, b.MaxArgsBytes, b.MaxResultBytes, b.MaxGas = ChainID, dispatchQueue, 2_048, 1_024, 1_000_000
				return &dispatch.MsgRegisterBinding{Owner: funder, Binding: b}
			}
			c.OK(limits(dispatch.Binding{Id: "fund/counter", Runtime: dispatch.Runtime_RUNTIME_WASM, Address: counter, Interface: "counter/1", Methods: []string{"increment"}}))
			c.OK(limits(dispatch.Binding{Id: "fund/origin", Runtime: dispatch.Runtime_RUNTIME_WASM, Address: origin, Interface: "origin/1", Methods: []string{"on_reply", "send"}}))
			c.OK(limits(dispatch.Binding{Id: "fund/native", Runtime: dispatch.Runtime_RUNTIME_NATIVE, Handler: "pledgeway", Interface: "pledgeway/1", Methods: []string{"reserve"}}))
			c.OK(&dispatch.MsgRegisterBinding{Owner: funder, Binding: dispatch.Binding{
				Id: "fund/me", ChainId: ChainID, Runtime: dispatch.Runtime_RUNTIME_NATIVE, Address: funder, Interface: "account/1",
			}})

			// An account calls the contract.
			sent := Must[dispatch.MsgSendCallResponse](c, &dispatch.MsgSendCall{
				Sender: funder, OperationId: "one", Origin: "fund/me", Target: "fund/counter", Interface: "counter/1",
				Method: "increment", Args: []byte(`{}`), Deadline: c.In(1_000), GasLimit: 500_000,
			})

			// The contract reserves collateral.
			args, err := proto.Marshal(&collateral.MsgReserve{
				Signer: origin, Id: "fund/held", Vault: "fund/main", Amount: sdk.NewInt64Coin(Denom, 400),
				Beneficiary: c.Actor("supplier").String(), Purpose: "fund/purpose", Handler: "obligations.fund", Expires: c.In(5_000),
			})
			require.NoError(t, err)
			require.NoError(t, c.emit(origin, &dispatch.MsgSendCall{
				Sender: origin, OperationId: "one", Origin: "fund/origin", Target: "fund/native", Interface: "pledgeway/1",
				Method: "reserve", Args: args, Deadline: c.In(1_000), GasLimit: 1_000_000, ReplyMethod: "on_reply", ReplyGasLimit: 500_000,
			}))

			restart()
			out := c.runCommand(sent.Command)
			require.Equal(t, topics.CommandState_COMMAND_STATE_SUCCEEDED, out.State, out.LastAttempt)
			require.Equal(t, dispatch.CallState_CALL_STATE_SUCCEEDED, c.callOf("fund/me").State, c.callOf("fund/me").Receipt)

			call := c.callOf("fund/origin")
			c.runCommand(call.Command)
			call = c.callOf("fund/origin")
			require.Equal(t, dispatch.CallState_CALL_STATE_SUCCEEDED, call.State, call.Receipt)
			held, err := c.Collateral().Reservation(c.Ctx, &collateral.QueryReservationRequest{Id: "fund/held"})
			require.NoError(t, err)
			require.Equal(t, sdkmath.NewInt(400), held.Reservation.Remaining)

			restart()
			c.runCommand(call.Command)
			c.runCommand(sent.Command)
			require.Empty(t, c.contractState(origin, "count"))
			for range 2 {
				require.Equal(t, topics.CommandState_COMMAND_STATE_SUCCEEDED, c.runCommand(call.ReplyCommand).State)
			}
			require.Equal(t, "1", c.contractState(origin, "count"))
			require.Contains(t, c.contractState(origin, "reply"), call.Id)

			// The application's own guard is in place: a contract that a
			// delivery reached cannot pay.
			c.OK(&banktypes.MsgSend{FromAddress: funder, ToAddress: origin, Amount: sdk.NewCoins(sdk.NewInt64Coin(Denom, 100))})
			pay := fmt.Sprintf(`{"bank":{"send":{"to_address":"%s","amount":[{"denom":"%s","amount":"100"}]}}}`, c.Actor("mallory"), Denom)
			thief := Must[dispatch.MsgSendCallResponse](c, &dispatch.MsgSendCall{
				Sender: funder, OperationId: "pay", Origin: "fund/me", Target: "fund/origin", Interface: "origin/1",
				Method: "send", Args: []byte(pay), Deadline: c.In(1_000), GasLimit: 500_000,
			})
			c.runCommand(thief.Command)
			res, err := c.calls().Call(c.Ctx, &dispatch.QueryCallRequest{Id: thief.Call})
			require.NoError(t, err)
			require.Equal(t, dispatch.CallState_CALL_STATE_FAILED, res.Call.State)
			require.Contains(t, res.Call.Receipt.Error, pledgeway.ErrNotAllowed.Error())
			require.EqualValues(t, 100, c.Balance(sdk.MustAccAddressFromBech32(origin), Denom))
		})
	}
}
