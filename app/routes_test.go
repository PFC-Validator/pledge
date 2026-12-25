package app_test

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"cosmossdk.io/math"
	abci "github.com/cometbft/cometbft/abci/types"
	dbm "github.com/cosmos/cosmos-db"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"
	transfertypes "github.com/cosmos/ibc-go/v11/modules/apps/transfer/types"
	channeltypes "github.com/cosmos/ibc-go/v11/modules/core/04-channel/types"
	ibctesting "github.com/cosmos/ibc-go/v11/testing"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/stretchr/testify/require"

	riskkeeper "github.com/terra-money/core/v2/x/operationalrisk/keeper"
	risk "github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	policy "github.com/terra-money/core/v2/x/policy/types"
	"github.com/terra-money/core/v2/x/routes/cctp"
	routeskeeper "github.com/terra-money/core/v2/x/routes/keeper"
	routes "github.com/terra-money/core/v2/x/routes/types"
	topics "github.com/terra-money/core/v2/x/topics/types"
)

// Who sends what on the source chain. Zero relays.
const (
	routeOwner = iota + 1
	routeApplicant
	routeOperator
	routeObserver
	routeStranger
)

const (
	hub      = "desk/hub"
	direct   = "desk/direct"   // without a CCTP leg
	indirect = "desk/indirect" // with one
)

var (
	routeUnit     string // the chain's own denom, which the application sets when it starts
	routeAttester = secp256k1.PrivKeyFromBytes([]byte{9})
	routeBurnt    = cctp.Word([]byte("source dollar"))
)

// corridor is two chains of this application with an ICS-20 channel between
// them. Every step is a signed transaction, and the relayer carries proofs.
type corridor struct {
	t     *testing.T
	coord *ibctesting.Coordinator
	path  *ibctesting.Path
	a, b  *ibctesting.TestChain
	nonce uint64
}

func newCorridor(t *testing.T) *corridor {
	coord := ibctesting.NewCustomAppCoordinator(t, 0, nil)
	c := &corridor{t: t, coord: coord, a: ibcChain(t, coord, "Pledgeway-1"), b: ibcChain(t, coord, "Pledgeway-2")}
	routeUnit = sdk.DefaultBondDenom
	coord.Chains[c.a.ChainID], coord.Chains[c.b.ChainID] = c.a, c.b
	c.path = ibctesting.NewTransferPath(c.a, c.b)
	c.path.Setup()

	params := routes.DefaultParams()
	params.SimulatedCctp = &routes.SimulatedCCTP{
		Domain: 4, Attesters: [][]byte{cctp.Address(routeAttester.PubKey())}, Threshold: 1,
		Tokens: []routes.SimulatedToken{{SourceDomain: 6, BurnToken: routeBurnt[:], Denom: routeUnit}},
	}
	_, err := c.server().UpdateParams(c.a.GetContext(), &routes.MsgUpdateParams{Authority: authtypes.NewModuleAddress(govtypes.ModuleName).String(), Params: params})
	require.NoError(t, err)
	c.do(routeOwner, &banktypes.MsgSend{FromAddress: c.who(routeOwner), ToAddress: routes.SimulatedSupply().String(), Amount: sdk.NewCoins(sdk.NewInt64Coin(routeUnit, 10_000))})
	// The harness gives everyone more than an int64 holds.
	all := c.app().Keepers.BankKeeper.GetBalance(c.a.GetContext(), c.address(routeApplicant), routeUnit)
	c.do(routeApplicant, &banktypes.MsgSend{FromAddress: c.who(routeApplicant), ToAddress: c.who(routeStranger), Amount: sdk.NewCoins(all.SubAmount(math.NewInt(10_000)))})
	c.do(routeOwner, &policy.MsgCreateNamespace{Owner: c.who(routeOwner), Name: "desk"})
	c.account(hub)
	config := c.config(hub)
	c.route(indirect, config)
	config.Cctp = nil
	c.route(direct, config)
	return c
}

func (c *corridor) app() *ibcApp { return c.a.App.(*ibcApp) }
func (c *corridor) server() routes.MsgServer {
	return routeskeeper.NewMsgServerImpl(c.app().Keepers.RoutesKeeper)
}
func (c *corridor) query() routes.QueryServer {
	return routeskeeper.NewQueryServerImpl(c.app().Keepers.RoutesKeeper)
}
func (c *corridor) address(i int) sdk.AccAddress {
	return c.a.SenderAccounts[i].SenderAccount.GetAddress()
}
func (c *corridor) who(i int) string { return c.address(i).String() }

// try sends a transaction from an account of the source chain.
func (c *corridor) try(i int, msgs ...sdk.Msg) (*abci.ExecTxResult, error) {
	c.t.Helper()
	acc, key := c.a.SenderAccount, c.a.SenderPrivKey
	defer func() { c.a.SenderAccount, c.a.SenderPrivKey = acc, key }()
	c.a.SenderAccount, c.a.SenderPrivKey = c.a.SenderAccounts[i].SenderAccount, c.a.SenderAccounts[i].SenderPrivKey
	res, err := c.a.SendMsgs(msgs...)
	c.sound()
	return res, err
}

func (c *corridor) do(i int, msgs ...sdk.Msg) *abci.ExecTxResult {
	c.t.Helper()
	res, err := c.try(i, msgs...)
	require.NoError(c.t, err)
	for _, e := range res.Events {
		require.NotEqual(c.t, routes.EventSettlementSkipped, e.Type, e)
	}
	return res
}

func (c *corridor) refused(why string, i int, msg sdk.Msg) {
	c.t.Helper()
	_, err := c.try(i, msg)
	require.ErrorContains(c.t, err, why)
}

func (c *corridor) sound() {
	c.t.Helper()
	msg, broken := c.app().Keepers.RoutesKeeper.Invariant(c.a.GetContext())
	require.False(c.t, broken, msg)
}

func (c *corridor) account(id string) {
	c.do(routeOwner, &routes.MsgCreateAccount{Owner: c.who(routeOwner), Id: id, Denoms: []string{routeUnit}})
}

func (c *corridor) config(account string) routes.RouteConfig {
	return routes.RouteConfig{
		Account: account, Denom: routeUnit, Trace: routeUnit, DestinationTrace: "transfer/" + c.path.EndpointB.ChannelID + "/" + routeUnit,
		Cctp: &routes.CCTPConfig{Adapter: routes.SimulatedAdapter, SourceDomain: 6, DestinationDomain: 4, BurnToken: routeBurnt[:], BurnObserver: c.who(routeObserver), MinFinality: cctp.FinalityStandard},
		Ibc: routes.IBCConfig{
			Channel: c.path.EndpointA.ChannelID, CounterpartyChainId: c.b.ChainID, CounterpartyChannel: c.path.EndpointB.ChannelID,
			ReceiverPrefix: sdk.GetConfig().GetBech32AccountAddrPrefix(), TimeoutSeconds: 3600,
		},
		MaxAmount: math.NewInt(1_000), Closes: pledgeway.Deadline{Height: 100_000}, Operators: []string{c.who(routeOperator)},
	}
}

func (c *corridor) route(id string, config routes.RouteConfig) {
	owner := c.who(routeOwner)
	c.do(routeOwner,
		&routes.MsgSetRoute{Owner: owner, Id: id, Version: 1, Config: config},
		&routes.MsgActivateRoute{Owner: owner, Id: id, Version: 1},
		&policy.MsgSetRules{Signer: owner, Rules: policy.Rules{
			Scope: id, Admin: owner, Recovery: []string{owner}, RecoveryThreshold: 1, RelaxationDelayBlocks: 10,
			Grants:  []policy.Grant{{Principal: c.who(routeApplicant), Denom: routeUnit, MaxAmount: math.NewInt(1_000), Actions: []string{routes.ActionSend, routes.ActionRecover}}},
			Budgets: []policy.Budget{{Denom: routeUnit, Capacity: math.NewInt(500), RefillPerBlock: math.ZeroInt()}},
		}})
}

// beneficiary has never received anything on the destination.
func beneficiary(request string) sdk.AccAddress {
	return sdk.AccAddress(pledgeway.Hash([]byte(request))[:20])
}

func (c *corridor) terms(request, route string, in, out int64) routes.Terms {
	return routes.Terms{
		Request: request, Route: route, RouteVersion: 1, Applicant: c.who(routeApplicant), AmountIn: math.NewInt(in), AmountOut: math.NewInt(out), MaxFee: math.ZeroInt(),
		Beneficiary: beneficiary(request).String(), Deadline: pledgeway.Deadline{Height: 90_000},
	}
}

func (c *corridor) open(t routes.Terms) {
	c.do(routeApplicant, &routes.MsgOpenRequest{Applicant: t.Applicant, Terms: t})
}

func (c *corridor) message(request string, amount int64) (message, attestation []byte) {
	c.nonce++
	b, err := (cctp.Message{
		SourceDomain: 6, DestinationDomain: 4, Nonce: cctp.Word(sdk.Uint64ToBigEndian(c.nonce)), MinFinality: 2000, Finality: 2000,
		BurnToken: routeBurnt, MintRecipient: cctp.Word(routes.AccountAddress(hub)), Amount: math.NewInt(amount), MaxFee: math.ZeroInt(), Fee: math.ZeroInt(),
		ExpirationBlock: math.ZeroInt(), Hook: c.get(request).Request.Commitment,
	}).Encode()
	require.NoError(c.t, err)
	return b, cctp.Simulate(b, routeAttester)
}

// fund takes an indirect request to its confirmed mint.
func (c *corridor) fund(request string, in, out int64) {
	c.t.Helper()
	c.open(c.terms(request, indirect, in, out))
	m, a := c.message(request, in)
	c.do(routeObserver, &routes.MsgReportBurn{Observer: c.who(routeObserver), Request: request, Burn: routes.Burn{SourceTx: "0x" + fmt.Sprint(c.nonce), SourceHeight: 1}})
	c.do(routeStranger, &routes.MsgConfirmAttestation{Signer: c.who(routeStranger), Request: request, Message: m, Attestation: a})
	c.refused("pledgeway/", routeOperator, c.dispatchMsg(request))
	c.do(routeStranger, &routes.MsgSimulateMint{Signer: c.who(routeStranger), Message: m, Attestation: a})
	c.do(routeStranger, &routes.MsgConfirmMint{Signer: c.who(routeStranger), Request: request, Mint: routes.MintID(6, sdkWord(c.nonce))})
}

func sdkWord(nonce uint64) []byte { w := cctp.Word(sdk.Uint64ToBigEndian(nonce)); return w[:] }

func (c *corridor) dispatchMsg(request string) sdk.Msg {
	return &routes.MsgDispatch{Signer: c.who(routeOperator), Request: request}
}

func (c *corridor) recoverMsg(request string) sdk.Msg {
	return &routes.MsgRecover{Signer: c.who(routeApplicant), Request: request}
}

// dispatch sends the packet and returns what a relayer sees.
func (c *corridor) dispatch(request string) channeltypes.Packet {
	c.t.Helper()
	p, err := ibctesting.ParseV1PacketFromEvents(c.do(routeOperator, c.dispatchMsg(request)).Events)
	require.NoError(c.t, err)
	return p
}

// receive delivers a packet on the destination and returns its answer.
func (c *corridor) receive(p channeltypes.Packet) []byte {
	c.t.Helper()
	require.NoError(c.t, c.path.EndpointB.UpdateClient())
	res, err := c.path.EndpointB.RecvPacketWithResult(p)
	require.NoError(c.t, err)
	ack, err := ibctesting.ParseAckFromEvents(res.Events)
	require.NoError(c.t, err)
	return ack
}

func (c *corridor) acknowledge(p channeltypes.Packet, ack []byte) {
	c.t.Helper()
	require.NoError(c.t, c.path.EndpointA.UpdateClient())
	require.NoError(c.t, c.path.EndpointA.AcknowledgePacket(p, ack))
	c.sound()
}

func (c *corridor) get(request string) *routes.QueryRequestResponse {
	c.t.Helper()
	res, err := c.query().Request(c.a.GetContext(), &routes.QueryRequestRequest{Id: request})
	require.NoError(c.t, err)
	return res
}

func (c *corridor) state(request string, state routes.RequestState, holder routes.Holder) *routes.QueryRequestResponse {
	c.t.Helper()
	res := c.get(request)
	require.Equal(c.t, state, res.Request.State)
	require.Equal(c.t, holder, res.Legs[len(res.Legs)-1].Holder)
	return res
}

func (c *corridor) source(a sdk.AccAddress) int64 {
	return c.app().Keepers.BankKeeper.GetBalance(c.a.GetContext(), a, routeUnit).Amount.Int64()
}

// arrived is what a request's beneficiary has on the destination.
func (c *corridor) arrived(request string) int64 {
	denom := transfertypes.ExtractDenomFromPath("transfer/" + c.path.EndpointB.ChannelID + "/" + routeUnit).IBCDenom()
	return c.b.App.(*ibcApp).Keepers.BankKeeper.GetBalance(c.b.GetContext(), beneficiary(request), denom).Amount.Int64()
}

func (c *corridor) position(account string) routes.Position {
	c.t.Helper()
	res, err := c.query().Account(c.a.GetContext(), &routes.QueryAccountRequest{Id: account})
	require.NoError(c.t, err)
	return res.Positions[0]
}

// restart closes the source chain's process and opens a new one on its
// database. The home directory is new: Close leaves the wasm cache in the old
// one locked, and no test stores a contract.
func (c *corridor) restart() {
	c.t.Helper()
	c.a.NextBlock() // commits what the test wrote directly
	a := c.app()
	require.NoError(c.t, a.Close())
	a.TerraApp = openIBCApp(a.db, setupSimulationHome(c.t, c.t.TempDir()), c.a.ChainID)
	c.a.NextBlock()
}

// lose moves money out of an account without the ledger, as a bug or a chain
// upgrade could.
func (c *corridor) lose(account string, amount int64) {
	from, to := routes.AccountAddress(account), c.address(routeStranger)
	if amount < 0 {
		from, to, amount = to, from, -amount
	}
	require.NoError(c.t, c.app().Keepers.BankKeeper.SendCoins(c.a.GetContext(), from, to, sdk.NewCoins(sdk.NewInt64Coin(routeUnit, amount))))
	c.a.NextBlock()
}

func TestRouteDeliversOverIBC(t *testing.T) {
	c := newCorridor(t)
	c.fund("desk/r1", 100, 90)
	c.state("desk/r1", routes.RequestState_REQUEST_STATE_READY, routes.Holder_HOLDER_INTERMEDIATE)
	p := c.dispatch("desk/r1")
	require.EqualValues(t, 10, c.source(routes.AccountAddress(hub)))
	ack := c.receive(p)
	require.EqualValues(t, 90, c.arrived("desk/r1"))
	c.state("desk/r1", routes.RequestState_REQUEST_STATE_IN_FLIGHT, routes.Holder_HOLDER_IBC)
	c.acknowledge(p, ack)

	res := c.state("desk/r1", routes.RequestState_REQUEST_STATE_DELIVERED, routes.Holder_HOLDER_BENEFICIARY)
	require.Equal(t, routes.Outcome_OUTCOME_DELIVERED, res.Receipt.Outcome)
	require.True(t, res.Receipt.Simulated)
	require.Equal(t, beneficiary("desk/r1").String(), res.Receipt.Recipient)
	require.Equal(t, c.b.App.(*ibcApp).Keepers.BankKeeper.GetAllBalances(c.b.GetContext(), beneficiary("desk/r1")),
		sdk.NewCoins(sdk.NewCoin(res.Receipt.Denom, res.Receipt.Amount)), "the receipt names what the beneficiary has")
}

func TestDirectRoute(t *testing.T) {
	c := newCorridor(t)
	before := c.source(c.address(routeApplicant))
	terms := c.terms("desk/r1", direct, 90, 90)
	c.open(terms)
	c.open(terms)
	require.EqualValues(t, 90, before-c.source(c.address(routeApplicant)))
	terms.Beneficiary = beneficiary("other").String()
	c.refused("pledgeway/", routeApplicant, &routes.MsgOpenRequest{Applicant: terms.Applicant, Terms: terms})
	p := c.dispatch("desk/r1")
	c.acknowledge(p, c.receive(p))
	require.EqualValues(t, 90, c.arrived("desk/r1"))
	require.False(t, c.get("desk/r1").Receipt.Simulated)
}

func TestRouteRefundsAfterATimeout(t *testing.T) {
	c := newCorridor(t)
	c.fund("desk/r1", 100, 90)
	c.restart() // the worker stops after the mint
	c.state("desk/r1", routes.RequestState_REQUEST_STATE_READY, routes.Holder_HOLDER_INTERMEDIATE)
	p := c.dispatch("desk/r1")

	c.coord.IncrementTimeBy(2 * time.Hour)
	c.coord.CommitBlock(c.a, c.b)
	require.Greater(t, uint64(c.a.GetContext().BlockTime().UnixNano()), p.TimeoutTimestamp)
	c.refused("no proven outcome", routeApplicant, c.recoverMsg("desk/r1"))
	require.NoError(t, c.path.EndpointA.UpdateClient())
	c.refused("no proven outcome", routeApplicant, c.recoverMsg("desk/r1"))

	require.NoError(t, c.path.EndpointA.TimeoutPacket(p))
	c.state("desk/r1", routes.RequestState_REQUEST_STATE_REFUNDED, routes.Holder_HOLDER_INTERMEDIATE)
	require.EqualValues(t, 100, c.source(routes.AccountAddress(hub)))
	require.NoError(t, c.path.EndpointA.TimeoutPacket(p), "x/ibc ignores a second relay")
	require.EqualValues(t, 100, c.source(routes.AccountAddress(hub)))
	require.Error(t, c.path.EndpointB.RecvPacket(p), "the destination no longer accepts it")

	before := c.source(c.address(routeApplicant))
	for range 2 {
		c.do(routeApplicant, c.recoverMsg("desk/r1"))
	}
	require.EqualValues(t, 100, c.source(c.address(routeApplicant))-before)
	c.do(routeOperator, c.dispatchMsg("desk/r1"))
	require.Zero(t, c.source(routes.AccountAddress(hub)))
	res := c.state("desk/r1", routes.RequestState_REQUEST_STATE_RECOVERED, routes.Holder_HOLDER_RECOVERY)
	require.Equal(t, routes.Outcome_OUTCOME_RECOVERED, res.Receipt.Outcome)
	require.Zero(t, c.arrived("desk/r1"))
}

func TestRouteRefundsAfterAnErrorAck(t *testing.T) {
	c := newCorridor(t)
	terms := c.terms("desk/r1", direct, 90, 90)
	// The destination does not pay into a module's account.
	terms.Beneficiary = authtypes.NewModuleAddress(govtypes.ModuleName).String()
	if !c.b.App.(*ibcApp).Keepers.BankKeeper.BlockedAddr(authtypes.NewModuleAddress(govtypes.ModuleName)) {
		terms.Beneficiary = authtypes.NewModuleAddress(authtypes.FeeCollectorName).String()
	}
	c.open(terms)
	p := c.dispatch("desk/r1")
	ack := c.receive(p)
	var answer channeltypes.Acknowledgement
	transfertypes.ModuleCdc.MustUnmarshalJSON(ack, &answer)
	require.False(t, answer.Success())
	c.refused("no proven outcome", routeApplicant, c.recoverMsg("desk/r1"))
	c.acknowledge(p, ack)
	c.acknowledge(p, ack)
	c.state("desk/r1", routes.RequestState_REQUEST_STATE_REFUNDED, routes.Holder_HOLDER_INTERMEDIATE)
	require.EqualValues(t, 90, c.source(routes.AccountAddress(hub)))
	c.do(routeApplicant, c.recoverMsg("desk/r1"))
	require.Zero(t, c.source(routes.AccountAddress(hub)))
}

// The destination pays the beneficiary and nobody relays the answer. Until
// it arrives, the source must neither send again nor give the money back.
func TestLateSuccessAfterARestart(t *testing.T) {
	c := newCorridor(t)
	c.fund("desk/r1", 100, 90)
	operator := c.who(routeOperator)
	c.do(routeOwner, &topics.MsgCreateTopic{Owner: c.who(routeOwner), Topic: topics.Topic{Id: "desk/sends", Visibility: topics.Visibility_VISIBILITY_PUBLIC,
		Publishers: []string{operator}, Executors: []string{operator}, Handlers: []string{routes.HandlerDispatch}}})
	body, err := (&routes.DispatchCommand{Request: "desk/r1"}).Marshal()
	require.NoError(t, err)
	enqueue := func(id string) {
		c.do(routeOperator, &topics.MsgEnqueue{Publisher: operator, Topic: "desk/sends", CommandId: id, Handler: routes.HandlerDispatch, HandlerVersion: 1, Body: body})
	}
	execute := func(id string) sdk.Msg {
		return &topics.MsgExecute{Executor: operator, Topic: "desk/sends", CommandId: id}
	}
	enqueue("send")
	p, err := ibctesting.ParseV1PacketFromEvents(c.do(routeOperator, execute("send")).Events)
	require.NoError(t, err)
	ack := c.receive(p)
	require.EqualValues(t, 90, c.arrived("desk/r1"))

	c.restart()
	c.coord.IncrementTimeBy(2 * time.Hour)
	c.coord.CommitBlock(c.a, c.b)
	enqueue("send-again")
	sends := 0
	for _, msg := range []sdk.Msg{execute("send"), execute("send-again"), c.dispatchMsg("desk/r1")} {
		if _, err := ibctesting.ParseV1PacketFromEvents(c.do(routeOperator, msg).Events); err == nil {
			sends++
		}
	}
	require.Zero(t, sends)
	c.refused("no proven outcome", routeApplicant, c.recoverMsg("desk/r1"))
	require.NoError(t, c.path.EndpointA.UpdateClient())
	require.Error(t, c.path.EndpointA.TimeoutPacket(p), "there is no proof that it was not received")
	c.state("desk/r1", routes.RequestState_REQUEST_STATE_IN_FLIGHT, routes.Holder_HOLDER_IBC)

	for range 3 {
		c.acknowledge(p, ack)
	}
	c.restart()
	c.acknowledge(p, ack)
	res := c.state("desk/r1", routes.RequestState_REQUEST_STATE_DELIVERED, routes.Holder_HOLDER_BENEFICIARY)
	require.Equal(t, routes.Outcome_OUTCOME_DELIVERED, res.Receipt.Outcome)
	kinds := map[routes.MovementKind]int{}
	moves, err := c.query().Movements(c.a.GetContext(), &routes.QueryMovementsRequest{Account: hub, Denom: routeUnit})
	require.NoError(t, err)
	for _, m := range moves.Movements {
		kinds[m.Kind]++
	}
	require.Equal(t, map[routes.MovementKind]int{routes.MovementKind_MOVEMENT_KIND_MINT: 1, routes.MovementKind_MOVEMENT_KIND_SEND: 1}, kinds)
	require.EqualValues(t, 90, c.arrived("desk/r1"))
	require.EqualValues(t, 10, c.source(routes.AccountAddress(hub)))
	_, received := c.b.App.GetIBCKeeper().ChannelKeeper.GetPacketReceipt(c.b.GetContext(), p.DestinationPort, p.DestinationChannel, p.Sequence)
	require.True(t, received)
}

func TestShortfallPausesTheAccountOnly(t *testing.T) {
	c := newCorridor(t)
	c.fund("desk/r1", 100, 90)
	p := c.dispatch("desk/r1")
	require.EqualValues(t, 10, c.source(routes.AccountAddress(hub)), "at the source height before the answer")
	observe := func() *routes.QuerySamplesResponse {
		c.do(routeStranger, &routes.MsgObserveBalance{Signer: c.who(routeStranger), Account: hub, Denom: routeUnit})
		res, err := c.query().Samples(c.a.GetContext(), &routes.QuerySamplesRequest{Account: hub, Denom: routeUnit})
		require.NoError(t, err)
		return res
	}
	c.open(c.terms("desk/r2", direct, 9, 9))
	solvent := observe().Samples[0].Height

	c.lose(hub, 1)
	now := c.position(hub)
	require.True(t, now.Paused)
	require.Equal(t, math.OneInt(), now.Missing)
	require.EqualValues(t, 1, now.Ledger.Incident)
	c.refused("pauses uluna of account desk/hub", routeApplicant, c.recoverMsg("desk/r2"))
	c.refused("pauses uluna of account desk/hub", routeOperator, c.dispatchMsg("desk/r2")) // through the second route
	c.refused("pauses uluna of account desk/hub", routeApplicant, &routes.MsgOpenRequest{Applicant: c.who(routeApplicant), Terms: c.terms("desk/r3", direct, 5, 5)})

	c.acknowledge(p, c.receive(p))
	c.state("desk/r1", routes.RequestState_REQUEST_STATE_DELIVERED, routes.Holder_HOLDER_BENEFICIARY)
	require.EqualValues(t, 90, c.arrived("desk/r1"))

	c.account("desk/spoke")
	config := c.config("desk/spoke")
	config.Cctp = nil
	c.route("desk/other", config)
	c.open(c.terms("desk/r4", "desk/other", 20, 20))
	q := c.dispatch("desk/r4")
	c.acknowledge(q, c.receive(q))
	require.EqualValues(t, 20, c.arrived("desk/r4"))

	owner := c.who(routeOwner)
	resume := func(height int64) sdk.Msg {
		return &routes.MsgResume{Owner: owner, Incident: 1, SampleHeight: height, Reason: "returned"}
	}
	correct := func(kind routes.MovementKind) sdk.Msg {
		return &routes.MsgCorrect{Owner: owner, OperationId: kind.String(), Account: hub, Denom: routeUnit, Kind: kind, Amount: math.OneInt(), Reference: "bank transfer"}
	}
	c.refused("stale", routeOwner, resume(solvent))
	c.restart()
	c.lose(hub, -1)
	c.refused("stale", routeOwner, resume(solvent))
	c.refused("pauses uluna of account desk/hub", routeOperator, c.dispatchMsg("desk/r2"))
	c.do(routeOwner, correct(routes.MovementKind_MOVEMENT_KIND_CORRECTION_DEBIT))
	c.do(routeOwner, correct(routes.MovementKind_MOVEMENT_KIND_CORRECTION_CREDIT))
	c.refused("stale", routeOwner, resume(solvent))
	samples := observe().Samples
	fresh := samples[len(samples)-1].Height
	c.refused("pledgeway/", routeApplicant, &routes.MsgResume{Owner: c.who(routeApplicant), Incident: 1, SampleHeight: fresh, Reason: "x"})
	c.do(routeOwner, resume(fresh))

	last := c.dispatch("desk/r2")
	c.acknowledge(last, c.receive(last))
	require.EqualValues(t, 9, c.arrived("desk/r2"))
	i, err := c.query().Incident(c.a.GetContext(), &routes.QueryIncidentRequest{Id: 1})
	require.NoError(t, err)
	require.Equal(t, routes.IncidentState_INCIDENT_STATE_RESOLVED, i.Incident.State)
}

// The runtime limits of the route and of the account apply to a send, follow
// its outcome, and never stop one.
func TestRouteUsesOperationalRisk(t *testing.T) {
	c := newCorridor(t)
	owner := c.who(routeOwner)
	all := []risk.State{risk.State_STATE_NORMAL, risk.State_STATE_RESTRICTED, risk.State_STATE_EXIT_ONLY, risk.State_STATE_HALTED}
	handler := riskkeeper.NativeHandler(routes.ModuleName, 1)
	scopes := []string{"route/" + direct, "intermediate_account/" + hub}
	for _, scope := range scopes {
		c.do(routeOwner, &risk.MsgRegisterScope{Owner: owner, NamespaceOwner: owner, Appointment: risk.Appointment_APPOINTMENT_NAMESPACE, Version: risk.ScopeVersion{
			Scope: scope, Handler: handler, EventVersion: risk.EventVersion,
			Actions: []risk.Action{
				{Name: routes.ActionSend, Permitted: all[:1], Budgets: []string{"outflow"}},
				{Name: routes.ActionRecover, Permitted: all[:3]},
				{Name: risk.ActionReceive, Permitted: all}, {Name: risk.ActionRecord, Permitted: all},
			},
			Budgets: []risk.Budget{{Id: "outflow", Measure: routeUnit, Capacity: math.NewInt(100), MaxBoundaryBurst: math.NewInt(100),
				Algorithm: risk.WindowAlgorithm_WINDOW_ALGORITHM_ROLLING, Unit: risk.WindowUnit_WINDOW_UNIT_BLOCKS, Window: 1_000, BucketWidth: 50,
				Refill: risk.RefillRule_REFILL_RULE_EXPIRY}},
			Signals: []risk.Signal{{Name: routes.SignalShortfall + "0", SchemaVersion: 1, Unit: routeUnit, Producer: handler.Address, Source: "ledger",
				MaxAgeSeconds: 600, MaxFutureSkewSeconds: 30, StaleState: risk.State_STATE_RESTRICTED, ConflictState: risk.State_STATE_RESTRICTED, History: 4}},
			Triggers: []risk.Trigger{{Id: "short", Kind: risk.TriggerKind_TRIGGER_KIND_ABOVE, Signal: routes.SignalShortfall + "0",
				Bound: math.OneInt(), ClearBound: math.ZeroInt(), TargetState: risk.State_STATE_EXIT_ONLY}},
			Recovery: risk.RecoveryRule{Guardian: c.who(routeObserver), Requester: c.who(routeOperator), Reconciler: handler.Address,
				Authority: []string{c.who(routeStranger)}, Threshold: 1, DelayBlocks: 5, ExpiryBlocks: 50},
		}})
	}
	state := func(scope string) risk.State {
		r, err := riskkeeper.NewQueryServerImpl(c.app().Keepers.OperationalRiskKeeper).EffectiveState(c.a.GetContext(), &risk.QueryEffectiveStateRequest{Scope: scope})
		require.NoError(t, err)
		return r.OwnState
	}

	refused := c.terms("desk/r1", direct, 90, 90)
	refused.Beneficiary = authtypes.NewModuleAddress(authtypes.FeeCollectorName).String()
	c.open(refused)
	c.open(c.terms("desk/r2", direct, 20, 20))
	c.open(c.terms("desk/r3", direct, 30, 30))
	c.refused("pledgeway/7", routeOperator, c.dispatchMsg("desk/r1")) // nobody has looked at the balance yet
	c.do(routeStranger, &routes.MsgObserveBalance{Signer: c.who(routeStranger), Account: hub, Denom: routeUnit})
	p := c.dispatch("desk/r1")
	c.refused("pledgeway/7", routeOperator, c.dispatchMsg("desk/r2"))
	c.acknowledge(p, c.receive(p))
	c.state("desk/r1", routes.RequestState_REQUEST_STATE_REFUNDED, routes.Holder_HOLDER_INTERMEDIATE)
	q := c.dispatch("desk/r2") // the refund gave its capacity back
	require.Len(t, c.get("desk/r2").Request.RiskScopes, 2)

	c.lose(hub, 1)
	for _, scope := range scopes {
		require.Equal(t, risk.State_STATE_EXIT_ONLY, state(scope))
	}
	c.acknowledge(q, c.receive(q))
	c.state("desk/r2", routes.RequestState_REQUEST_STATE_DELIVERED, routes.Holder_HOLDER_BENEFICIARY)

	c.lose(hub, -1)
	for _, kind := range []routes.MovementKind{routes.MovementKind_MOVEMENT_KIND_CORRECTION_DEBIT, routes.MovementKind_MOVEMENT_KIND_CORRECTION_CREDIT} {
		c.do(routeOwner, &routes.MsgCorrect{Owner: owner, OperationId: kind.String(), Account: hub, Denom: routeUnit, Kind: kind, Amount: math.OneInt(), Reference: "returned"})
	}
	sample := c.a.GetContext().BlockHeight()
	c.do(routeOwner, &routes.MsgObserveBalance{Signer: owner, Account: hub, Denom: routeUnit})
	c.do(routeOwner, &routes.MsgResume{Owner: owner, Incident: 1, SampleHeight: sample, Reason: "returned"})
	for _, scope := range scopes {
		require.Equal(t, risk.State_STATE_EXIT_ONLY, state(scope), "only its own recovery ends a trip")
		_, err := c.app().Keepers.OperationalRiskKeeper.Reconciliations.Get(c.a.GetContext(), scope)
		require.NoError(t, err, "the snapshot for that recovery is there")
	}
	c.refused("pledgeway/7", routeOperator, c.dispatchMsg("desk/r3"))
	c.do(routeApplicant, c.recoverMsg("desk/r1"))
	c.do(routeApplicant, c.recoverMsg("desk/r3"))
}

// A chain that is exported while a packet is out settles it afterwards.
func TestExportKeepsRoutesInFlight(t *testing.T) {
	c := newCorridor(t)
	c.fund("desk/r1", 100, 90)
	c.dispatch("desk/r1")
	exported, err := c.app().ExportAppStateAndValidators(false, nil, nil)
	require.NoError(t, err)
	want := c.get("desk/r1")

	next := openIBCApp(dbm.NewMemDB(), setupSimulationHome(t, t.TempDir()), c.a.ChainID)
	t.Cleanup(func() { require.NoError(t, next.Close()) })
	now := c.a.GetContext().BlockTime()
	_, err = next.InitChain(&abci.RequestInitChain{ChainId: c.a.ChainID, Time: now, InitialHeight: exported.Height, ConsensusParams: &exported.ConsensusParams, AppStateBytes: exported.AppState})
	require.NoError(t, err)
	_, err = next.FinalizeBlock(&abci.RequestFinalizeBlock{Height: exported.Height, Time: now})
	require.NoError(t, err)
	_, err = next.Commit()
	require.NoError(t, err)
	got, err := routeskeeper.NewQueryServerImpl(next.Keepers.RoutesKeeper).Request(next.NewUncachedContext(false, c.a.ProposedHeader), &routes.QueryRequestRequest{Id: "desk/r1"})
	require.NoError(t, err)
	require.Equal(t, asJSON(t, want), asJSON(t, got))
}

func asJSON(t *testing.T, v any) string {
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return string(b)
}
