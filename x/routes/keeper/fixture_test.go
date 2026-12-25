package keeper_test

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"testing"
	"time"

	"cosmossdk.io/collections"
	corestore "cosmossdk.io/core/store"
	sdkmath "cosmossdk.io/math"
	codectestutil "github.com/cosmos/cosmos-sdk/codec/testutil"
	"github.com/cosmos/cosmos-sdk/runtime"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/bech32"
	transfertypes "github.com/cosmos/ibc-go/v11/modules/apps/transfer/types"
	clienttypes "github.com/cosmos/ibc-go/v11/modules/core/02-client/types"
	channeltypes "github.com/cosmos/ibc-go/v11/modules/core/04-channel/types"
	ibcexported "github.com/cosmos/ibc-go/v11/modules/core/exported"
	ibctm "github.com/cosmos/ibc-go/v11/modules/light-clients/07-tendermint"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/stretchr/testify/require"

	risktypes "github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	policytypes "github.com/terra-money/core/v2/x/policy/types"
	"github.com/terra-money/core/v2/x/routes/cctp"
	"github.com/terra-money/core/v2/x/routes/keeper"
	"github.com/terra-money/core/v2/x/routes/types"
)

const (
	usd     = "utest"
	pool    = "acme/pool"
	mainID  = "acme/main"  // with a CCTP leg
	plainID = "acme/plain" // without one
)

var (
	owner     = account("owner")
	applicant = account("applicant")
	operator  = account("operator")
	observer  = account("observer")
	stranger  = account("stranger")
	executor  = account("executor")
	blocked   = account("blocked")
	gov       = account("gov")

	burnToken = cctp.Word([]byte("burn token"))
	attester  = secp256k1.PrivKeyFromBytes([]byte{7})
)

func account(name string) string {
	return sdk.AccAddress(append([]byte(name), make([]byte, 20-len(name))...)).String()
}

func addr(s string) sdk.AccAddress { return sdk.MustAccAddressFromBech32(s) }

func remote(prefix, name string) string {
	s, err := bech32.ConvertAndEncode(prefix, addr(account(name)))
	if err != nil {
		panic(err)
	}
	return s
}

func n(v int64) sdkmath.Int { return sdkmath.NewInt(v) }

func coin(v int64) sdk.Coin { return sdk.NewInt64Coin(usd, v) }

// fakeBank keeps balances in a store of its own, so that a cached context
// discards them as it does the real bank's.
type fakeBank struct {
	balances collections.Map[collections.Pair[string, string], sdkmath.Int]

	fail     error          // returned by the next sends, after they moved funds
	disabled bool           // SendEnabled is off
	short    int64          // how much less than sent arrives
	redirect sdk.AccAddress // where a send restriction sends the funds
	hook     func(ctx sdk.Context) error
}

func newFakeBank(store corestore.KVStoreService) *fakeBank {
	sb := collections.NewSchemaBuilder(store)
	b := &fakeBank{balances: collections.NewMap(sb, collections.NewPrefix(1), "balances",
		collections.PairKeyCodec(collections.StringKey, collections.StringKey), sdk.IntValue)}
	if _, err := sb.Build(); err != nil {
		panic(err)
	}
	return b
}

func (b *fakeBank) GetBalance(ctx context.Context, a sdk.AccAddress, denom string) sdk.Coin {
	v, err := b.balances.Get(ctx, collections.Join(a.String(), denom))
	if errors.Is(err, collections.ErrNotFound) {
		return sdk.NewCoin(denom, sdkmath.ZeroInt())
	} else if err != nil {
		panic(err)
	}
	return sdk.NewCoin(denom, v)
}

func (b *fakeBank) SpendableCoin(ctx context.Context, a sdk.AccAddress, denom string) sdk.Coin {
	return b.GetBalance(ctx, a, denom)
}
func (b *fakeBank) HasSupply(context.Context, string) bool { return true }
func (b *fakeBank) BlockedAddr(a sdk.AccAddress) bool      { return a.String() == blocked }
func (b *fakeBank) add(ctx context.Context, a sdk.AccAddress, c sdk.Coin) {
	if err := b.balances.Set(ctx, collections.Join(a.String(), c.Denom), b.GetBalance(ctx, a, c.Denom).Amount.Add(c.Amount)); err != nil {
		panic(err)
	}
}

func (b *fakeBank) IsSendEnabledCoins(context.Context, ...sdk.Coin) error {
	if b.disabled {
		return errors.New("sends are disabled")
	}
	return nil
}

func (b *fakeBank) SendCoins(ctx context.Context, from, to sdk.AccAddress, amt sdk.Coins) error {
	if b.hook != nil {
		if err := b.hook(sdk.UnwrapSDKContext(ctx)); err != nil {
			return err
		}
	}
	if b.redirect != nil {
		to = b.redirect
	}
	for _, c := range amt {
		if b.GetBalance(ctx, from, c.Denom).Amount.LT(c.Amount) {
			return errors.New("insufficient funds")
		}
		b.add(ctx, from, sdk.Coin{Denom: c.Denom, Amount: c.Amount.Neg()})
		b.add(ctx, to, sdk.Coin{Denom: c.Denom, Amount: c.Amount.SubRaw(b.short)})
	}
	return b.fail
}

func (b *fakeBank) SendCoinsFromAccountToModule(context.Context, sdk.AccAddress, string, sdk.Coins) error {
	return errors.New("routes has no module account")
}

func (b *fakeBank) SendCoinsFromModuleToAccount(context.Context, string, sdk.AccAddress, sdk.Coins) error {
	return errors.New("routes has no module account")
}

// fakePolicy allows everything unless told otherwise, and keeps each charge in
// a store of its own.
type fakePolicy struct {
	expected.Policy
	charged collections.Map[string, string]
	granted map[string]bool
	denied  string // an action
	refuse  error
	last    policytypes.Action
}

func newFakePolicy(store corestore.KVStoreService) *fakePolicy {
	sb := collections.NewSchemaBuilder(store)
	p := &fakePolicy{
		charged: collections.NewMap(sb, collections.NewPrefix(1), "charged", collections.StringKey, collections.StringValue),
		granted: map[string]bool{applicant: true},
	}
	if _, err := sb.Build(); err != nil {
		panic(err)
	}
	return p
}

func (p *fakePolicy) NamespaceOwner(_ sdk.Context, namespace string) (sdk.AccAddress, error) {
	switch namespace {
	case "acme":
		return addr(owner), nil
	case "other":
		return addr(stranger), nil
	}
	return nil, pledgeway.ErrNotFound.Wrap(namespace)
}

func (p *fakePolicy) ClaimScope(ctx sdk.Context, scope string, owner sdk.AccAddress) error {
	return p.charged.Set(ctx, "scope "+scope, owner.String())
}

func (p *fakePolicy) Evaluate(_ sdk.Context, a policytypes.Action) (policytypes.Decision, error) {
	p.last = a
	d := policytypes.Decision{Outcome: policytypes.Outcome_OUTCOME_ALLOW, Granted: p.granted[a.Principal]}
	if a.Action == p.denied {
		d = policytypes.Decision{Outcome: policytypes.Outcome_OUTCOME_DENY, Reasons: []string{policytypes.ReasonMissingGrant}}
	}
	return d, a.Validate()
}

func (p *fakePolicy) charge(ctx sdk.Context, a policytypes.Action, state string) (policytypes.Decision, error) {
	d, err := p.Evaluate(ctx, a)
	if err != nil {
		return d, err
	}
	if has, err := p.charged.Has(ctx, a.Operation); err != nil || has {
		return d, errors.New("operation " + a.Operation + " was charged before")
	}
	if err := p.charged.Set(ctx, a.Operation, state); err != nil {
		return d, err
	}
	return d, p.refuse
}

func (p *fakePolicy) Authorize(ctx sdk.Context, a policytypes.Action) (policytypes.Decision, error) {
	return p.charge(ctx, a, "committed")
}

func (p *fakePolicy) ReserveBudget(ctx sdk.Context, a policytypes.Action) (policytypes.Decision, error) {
	return p.charge(ctx, a, "reserved")
}

func (p *fakePolicy) end(ctx sdk.Context, op, state string) error {
	if was, err := p.charged.Get(ctx, op); err != nil || was != "reserved" {
		return fmt.Errorf("operation %s is %q: %w", op, was, err)
	}
	return p.charged.Set(ctx, op, state)
}

func (p *fakePolicy) CommitBudget(ctx sdk.Context, op string) error {
	return p.end(ctx, op, "committed")
}

func (p *fakePolicy) ReleaseBudget(ctx sdk.Context, op string) error {
	return p.end(ctx, op, "released")
}

// fakeRisk covers the scopes it is told about. It keeps no state.
type fakeRisk struct {
	expected.OperationalRisk
	covered    map[string]bool
	refuse     error
	settled    []string
	observed   map[string][]risktypes.Observation
	reconciled map[string]uint64
}

func (r *fakeRisk) consume(req risktypes.Request) (risktypes.Operation, bool, error) {
	if !r.covered[req.Scope] {
		return risktypes.Operation{}, false, nil
	}
	return risktypes.Operation{Operation: req.Operation}, false, r.refuse
}

func (r *fakeRisk) AuthorizeAndConsume(_ sdk.Context, req risktypes.Request) (risktypes.Operation, bool, error) {
	return r.consume(req)
}

func (r *fakeRisk) ReserveRisk(_ sdk.Context, req risktypes.Request) (risktypes.Operation, bool, error) {
	if req.Leg == "" || req.EvidenceRule == "" {
		return risktypes.Operation{}, false, errors.New("incomplete reservation")
	}
	return r.consume(req)
}

func (r *fakeRisk) CommitRisk(_ sdk.Context, s risktypes.Settlement) (risktypes.Operation, bool, error) {
	r.settled = append(r.settled, "commit "+s.Scope)
	return risktypes.Operation{}, false, nil
}

func (r *fakeRisk) ReleaseRisk(_ sdk.Context, s risktypes.Settlement) (risktypes.Operation, bool, error) {
	r.settled = append(r.settled, "release "+s.Scope)
	return risktypes.Operation{}, false, nil
}

func (r *fakeRisk) Observe(_ sdk.Context, scope string, o risktypes.Observation) (risktypes.SignalOutcome, error) {
	r.observed[scope] = append(r.observed[scope], o)
	return 0, nil
}

func (r *fakeRisk) Reconcile(_ sdk.Context, scope string, _ []byte, _ int64, open uint64) error {
	r.reconciled[scope] = open
	return nil
}

// fakeIBC is one end of a channel. It keeps the commitments of its packets in
// a store of its own, and escrows and returns money as ICS-20 does.
type fakeIBC struct {
	bank    *fakeBank
	packets collections.Map[uint64, []byte]

	channel channeltypes.Channel
	chain   string
	trace   string
	extra   int64 // more than asked for leaves the account
	hook    func(sdk.Context) error
	refund  sdk.AccAddress // where a refund goes instead of to the sender
}

func newFakeIBC(store corestore.KVStoreService, bank *fakeBank) *fakeIBC {
	sb := collections.NewSchemaBuilder(store)
	f := &fakeIBC{
		bank: bank, chain: "remote-1", trace: usd,
		packets: collections.NewMap(sb, collections.NewPrefix(1), "packets", collections.Uint64Key, collections.BytesValue),
		channel: channeltypes.Channel{State: channeltypes.OPEN, Counterparty: channeltypes.NewCounterparty("transfer", "channel-7")},
	}
	if _, err := sb.Build(); err != nil {
		panic(err)
	}
	return f
}

var escrow = addr(account("escrow"))

func (f *fakeIBC) Transfer(goCtx context.Context, msg *transfertypes.MsgTransfer) (*transfertypes.MsgTransferResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	if f.hook != nil {
		if err := f.hook(ctx); err != nil {
			return nil, err
		}
	}
	if err := msg.ValidateBasic(); err != nil {
		return nil, err
	}
	sequence := uint64(1)
	if err := f.packets.Walk(ctx, nil, func(s uint64, _ []byte) (bool, error) { sequence = s + 1; return false, nil }); err != nil {
		return nil, err
	}
	data := transfertypes.NewFungibleTokenPacketData(f.trace, msg.Token.Amount.String(), msg.Sender, msg.Receiver, msg.Memo).GetBytes()
	if err := f.packets.Set(ctx, sequence, data); err != nil {
		return nil, err
	}
	return &transfertypes.MsgTransferResponse{Sequence: sequence}, f.bank.SendCoins(ctx, addr(msg.Sender), escrow, sdk.NewCoins(msg.Token.AddAmount(n(f.extra))))
}

func (f *fakeIBC) TokenFromCoin(_ sdk.Context, coin sdk.Coin) (transfertypes.Token, error) {
	return transfertypes.Token{Denom: transfertypes.ExtractDenomFromPath(f.trace), Amount: coin.Amount.String()}, nil
}

func (f *fakeIBC) GetChannel(_ sdk.Context, port, channel string) (channeltypes.Channel, bool) {
	return f.channel, port == "transfer" && channel == "channel-0"
}

func (f *fakeIBC) GetChannelClientState(sdk.Context, string, string) (string, ibcexported.ClientState, error) {
	return "07-tendermint-0", &ibctm.ClientState{ChainId: f.chain}, nil
}

func (f *fakeIBC) HasPacketCommitment(ctx sdk.Context, _, _ string, sequence uint64) bool {
	b, err := f.packets.Get(ctx, sequence)
	return err == nil && len(b) > 0
}

type fixture struct {
	*testing.T
	ctx    sdk.Context
	keys   map[string]*storetypes.KVStoreKey
	bank   *fakeBank
	policy *fakePolicy
	risk   *fakeRisk
	ibc    *fakeIBC
	k      *keeper.Keeper
	msg    types.MsgServer
	query  types.QueryServer
	nonce  uint64
}

// bare is a keeper without state.
func bare(t *testing.T) *fixture {
	t.Helper()
	keys := storetypes.NewKVStoreKeys(types.StoreKey, "bank", "policy", "ibc")
	f := &fixture{T: t, keys: keys, risk: &fakeRisk{covered: map[string]bool{}, observed: map[string][]risktypes.Observation{}, reconciled: map[string]uint64{}}}
	f.ctx = testutil.DefaultContextWithKeys(keys, nil, nil).WithBlockHeight(10).WithBlockTime(time.Unix(1_000, 0)).WithChainID("pledge-test")
	f.bank = newFakeBank(runtime.NewKVStoreService(keys["bank"]))
	f.policy = newFakePolicy(runtime.NewKVStoreService(keys["policy"]))
	f.ibc = newFakeIBC(runtime.NewKVStoreService(keys["ibc"]), f.bank)
	cdc := codectestutil.CodecOptions{}.NewCodec()
	f.k = keeper.NewKeeper(cdc, runtime.NewKVStoreService(keys[types.StoreKey]), f.bank, f.policy, f.risk, f.ibc, f.ibc, gov)
	f.k.EnableCCTP(f.k.SimulatedCCTP())
	f.msg, f.query = keeper.NewMsgServerImpl(f.k), keeper.NewQueryServerImpl(f.k)
	return f
}

func testParams() types.Params {
	p := types.DefaultParams()
	p.SimulatedCctp = &types.SimulatedCCTP{
		Domain: 4, Attesters: [][]byte{cctp.Address(attester.PubKey())}, Threshold: 1,
		Tokens: []types.SimulatedToken{{SourceDomain: 6, BurnToken: burnToken[:], Denom: usd}},
	}
	return p
}

// newFixture has an account and two active routes that draw on it.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := bare(t)
	g := types.DefaultGenesis()
	g.Params = testParams()
	require.NoError(t, f.k.InitGenesis(f.ctx, *g))
	f.bank.add(f.ctx, addr(applicant), coin(1_000_000))
	f.bank.add(f.ctx, addr(owner), coin(1_000_000))
	f.bank.add(f.ctx, types.SimulatedSupply(), coin(1_000_000))
	f.ok(f.msg.CreateAccount(f.ctx, &types.MsgCreateAccount{Owner: owner, Id: pool, Denoms: []string{usd, "uother"}}))
	f.route(mainID, f.config())
	plain := f.config()
	plain.Cctp = nil
	f.route(plainID, plain)
	return f
}

func (f *fixture) config() types.RouteConfig {
	return types.RouteConfig{
		Account: pool, Denom: usd, Trace: usd, DestinationTrace: "transfer/channel-7/" + usd,
		Cctp:      &types.CCTPConfig{Adapter: "simulated", SourceDomain: 6, DestinationDomain: 4, BurnToken: burnToken[:], BurnObserver: observer, MinFinality: cctp.FinalityStandard},
		Ibc:       types.IBCConfig{Channel: "channel-0", CounterpartyChainId: "remote-1", CounterpartyChannel: "channel-7", ReceiverPrefix: "remote", TimeoutSeconds: 600},
		MaxAmount: n(1_000), Closes: pledgeway.Deadline{Height: 1_000}, Operators: []string{operator},
	}
}

func (f *fixture) route(id string, c types.RouteConfig) {
	f.Helper()
	f.ok(f.msg.SetRoute(f.ctx, &types.MsgSetRoute{Owner: owner, Id: id, Version: 1, Config: c}))
	f.ok(f.msg.ActivateRoute(f.ctx, &types.MsgActivateRoute{Owner: owner, Id: id, Version: 1}))
}

func (f *fixture) terms(request, route string, in, out, fee int64) types.Terms {
	return types.Terms{
		Request: request, Route: route, RouteVersion: 1, Applicant: applicant, AmountIn: n(in), AmountOut: n(out), MaxFee: n(fee),
		Beneficiary: remote("remote", "beneficiary"), Deadline: pledgeway.Deadline{Height: 500},
	}
}

func (f *fixture) open(t types.Terms) []byte {
	f.Helper()
	res, err := f.msg.OpenRequest(f.ctx, &types.MsgOpenRequest{Applicant: t.Applicant, Terms: t})
	f.ok(res, err)
	return res.Commitment
}

// message is what a source domain would attest for a request.
func (f *fixture) message(commitment []byte, amount, fee int64) cctp.Message {
	f.nonce++
	return cctp.Message{
		SourceDomain: 6, DestinationDomain: 4, Nonce: cctp.Word(sdk.Uint64ToBigEndian(f.nonce)), MinFinality: 2000, Finality: 2000,
		BurnToken: burnToken, MintRecipient: cctp.Word(types.AccountAddress(pool)), Amount: n(amount), MaxFee: n(fee), Fee: n(fee),
		ExpirationBlock: n(0), Hook: commitment,
	}
}

func (f *fixture) attest(m cctp.Message) (message, attestation []byte) {
	f.Helper()
	b, err := m.Encode()
	require.NoError(f, err)
	return b, cctp.Simulate(b, attester)
}

func burn(tx string) types.Burn { return types.Burn{SourceTx: tx, SourceHeight: 5} }

// minted takes a request through its CCTP leg as far as the mint.
func (f *fixture) minted(request string, in, out, fee int64) (mint string) {
	f.Helper()
	m, a := f.attest(f.message(f.open(f.terms(request, mainID, in, out, fee)), in, fee))
	f.ok(f.msg.ReportBurn(f.ctx, &types.MsgReportBurn{Observer: observer, Request: request, Burn: burn("tx-" + nameOf(request))}))
	f.ok(f.msg.ConfirmAttestation(f.ctx, &types.MsgConfirmAttestation{Signer: stranger, Request: request, Message: m, Attestation: a}))
	res, err := f.msg.SimulateMint(f.ctx, &types.MsgSimulateMint{Signer: stranger, Message: m, Attestation: a})
	f.ok(res, err)
	return res.Mint
}

// gift is a mint to the account that no request asked for.
func (f *fixture) gift(amount int64) (mint string, message []byte) {
	f.Helper()
	m, a := f.attest(f.message([]byte("a gift"), amount, 0))
	res, err := f.msg.SimulateMint(f.ctx, &types.MsgSimulateMint{Signer: stranger, Message: m, Attestation: a})
	f.ok(res, err)
	f.next()
	return res.Mint, m
}

func (f *fixture) book(op, mint string, message []byte) (*types.MsgBookMintResponse, error) {
	return f.msg.BookMint(f.ctx, &types.MsgBookMint{Owner: owner, OperationId: op, Account: pool, Adapter: "simulated", Mint: mint, Message: message})
}

func nameOf(ref string) string { _, name, _ := pledgeway.ParseRef(ref, 100); return name }

// ready takes a request to the point where its packet can be sent.
func (f *fixture) ready(request string, in, out, fee int64) {
	f.Helper()
	mint := f.minted(request, in, out, fee)
	f.next()
	f.ok(f.msg.ConfirmMint(f.ctx, &types.MsgConfirmMint{Signer: stranger, Request: request, Mint: mint}))
}

func (f *fixture) dispatch(request string) types.Packet {
	f.Helper()
	res, err := f.msg.Dispatch(f.ctx, &types.MsgDispatch{Signer: operator, Request: request})
	f.ok(res, err)
	return res.Packet
}

func (f *fixture) recover(request string) (*types.MsgRecoverResponse, error) {
	return f.msg.Recover(f.ctx, &types.MsgRecover{Signer: applicant, Request: request})
}

// next runs the end of the block and starts another.
func (f *fixture) next() {
	f.Helper()
	require.NoError(f, f.k.EndBlocker(f.ctx))
	f.sound()
	f.ctx = f.ctx.WithBlockHeight(f.ctx.BlockHeight() + 1).WithBlockTime(f.ctx.BlockTime().Add(6 * time.Second))
}

// packet rebuilds what a relayer would carry.
func (f *fixture) packet(sequence uint64) channeltypes.Packet {
	f.Helper()
	data, err := f.ibc.packets.Get(f.ctx, sequence)
	require.NoError(f, err)
	return channeltypes.NewPacket(data, sequence, "transfer", "channel-0", "transfer", "channel-7", clienttypes.ZeroHeight(), 1)
}

// app plays x/ibc and the transfer module for an outcome: it forgets the
// commitment and returns the money unless the packet succeeded.
func (f *fixture) app(p channeltypes.Packet, refund bool) func(sdk.Context) error {
	return func(ctx sdk.Context) error {
		if err := f.ibc.packets.Set(ctx, p.Sequence, nil); err != nil {
			return err
		}
		if !refund {
			return nil
		}
		var data transfertypes.FungibleTokenPacketData
		transfertypes.ModuleCdc.MustUnmarshalJSON(p.Data, &data)
		amount, _ := sdkmath.NewIntFromString(data.Amount)
		to := addr(data.Sender)
		if f.ibc.refund != nil {
			to = f.ibc.refund
		}
		return f.bank.SendCoins(ctx, escrow, to, sdk.NewCoins(sdk.NewCoin(usd, amount)))
	}
}

var (
	ackOK    = channeltypes.NewResultAcknowledgement([]byte{1}).Acknowledgement()
	ackError = channeltypes.NewErrorAcknowledgement(errors.New("refused")).Acknowledgement()
)

func (f *fixture) ack(p channeltypes.Packet, ack []byte) error {
	return cachedWrite(f.ctx, func(ctx sdk.Context) error {
		return f.k.OnAcknowledgement(ctx, p, ack, f.app(p, string(ack) != string(ackOK)))
	})
}

func (f *fixture) timeout(p channeltypes.Packet) error {
	return cachedWrite(f.ctx, func(ctx sdk.Context) error { return f.k.OnTimeout(ctx, p, f.app(p, true)) })
}

// cachedWrite discards the writes of a failed message, as the application does.
func cachedWrite(ctx sdk.Context, do func(sdk.Context) error) error {
	cached, write := ctx.CacheContext()
	if err := do(cached); err != nil {
		return err
	}
	write()
	return nil
}

func (f *fixture) balance(a sdk.AccAddress) int64 {
	return f.bank.GetBalance(f.ctx, a, usd).Amount.Int64()
}

func (f *fixture) held() int64 { return f.balance(types.AccountAddress(pool)) }

// lose takes money out of the account behind the ledger's back.
func (f *fixture) lose(amount int64) {
	f.bank.add(f.ctx, types.AccountAddress(pool), sdk.Coin{Denom: usd, Amount: n(-amount)})
}

func (f *fixture) get(request string) *types.QueryRequestResponse {
	f.Helper()
	res, err := f.query.Request(f.ctx, &types.QueryRequestRequest{Id: request})
	require.NoError(f, err)
	return res
}

func (f *fixture) position() types.Position {
	f.Helper()
	res, err := f.query.Account(f.ctx, &types.QueryAccountRequest{Id: pool})
	require.NoError(f, err)
	return res.Positions[0]
}

// ok requires success and that the invariant holds afterwards.
func (f *fixture) ok(_ any, err error) {
	f.Helper()
	require.NoError(f, err)
	f.sound()
}

func (f *fixture) sound() {
	f.Helper()
	msg, broken := f.k.Invariant(f.ctx)
	require.False(f, broken, msg)
}

// refused requires that do fails with want and leaves every store as it was.
func (f *fixture) refused(want error, do func() (any, error)) {
	f.Helper()
	before := f.dump()
	_, err := do()
	require.ErrorIs(f, err, want)
	require.Equal(f, before, f.dump(), "a refused operation left writes behind")
}

// dump lists every key and value of every store.
func (f *fixture) dump() []string {
	var out []string
	for _, name := range []string{types.StoreKey, "bank", "policy", "ibc"} {
		it := f.ctx.KVStore(f.keys[name]).Iterator(nil, nil)
		for ; it.Valid(); it.Next() {
			out = append(out, name+" "+hex.EncodeToString(it.Key())+"="+hex.EncodeToString(it.Value()))
		}
		require.NoError(f, it.Close())
	}
	return out
}
