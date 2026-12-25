package keeper_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/codec"
	"github.com/cosmos/cosmos-sdk/runtime"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
	moduletestutil "github.com/cosmos/cosmos-sdk/types/module/testutil"
	"github.com/stretchr/testify/require"

	attestation "github.com/terra-money/core/v2/x/attestation/types"
	collateral "github.com/terra-money/core/v2/x/collateral/types"
	intents "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/obligations"
	"github.com/terra-money/core/v2/x/obligations/keeper"
	"github.com/terra-money/core/v2/x/obligations/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

const (
	chainID = "Pledgeway-1"
	denom   = "utest"
	r1      = "ns/R1"
	r2      = "ns/R2"
)

func account(name string) string {
	return sdk.AccAddress(pledgeway.Hash([]byte(name))[:20]).String()
}

var (
	supplier  = account("supplier")
	funder    = account("funder")
	servicer  = account("servicer")
	resolver  = account("resolver")
	treasury  = account("treasury")
	pool      = types.CommunityPoolAddress().String()
	stranger  = account("stranger")
	vault     = account("vault")
	blocked   = account("blocked")
	authority = account("authority")
)

const poolLedger = "the community pool"

var errSend = errors.New("the bank refused")

// world is the other modules. Balances and reservations are in a store of
// their own, so that a discarded context takes them back too.
type world struct {
	balances     collections.Map[collections.Pair[string, string], sdkmath.Int]
	reservations collections.Map[string, collateral.Reservation]
	issuers      map[string]attestation.Issuer
	records      map[string]attestation.Attestation
	invalid      map[string]string
	failSends    bool
	hold         bool
	disabled     bool
	onSend       func(sdk.Context)
	redirect     bool
}

func (w *world) balance(ctx context.Context, who, denom string) sdkmath.Int {
	b, err := w.balances.Get(ctx, collections.Join(who, denom))
	if err != nil {
		return sdkmath.ZeroInt()
	}
	return b
}

func (w *world) SpendableCoin(ctx context.Context, a sdk.AccAddress, d string) sdk.Coin {
	return sdk.NewCoin(d, w.balance(ctx, a.String(), d))
}
func (w *world) GetBalance(ctx context.Context, a sdk.AccAddress, d string) sdk.Coin {
	return w.SpendableCoin(ctx, a, d)
}
func (w *world) HasSupply(context.Context, string) bool { return true }
func (w *world) BlockedAddr(a sdk.AccAddress) bool {
	return a.String() == blocked || a.String() == pool
}
func (w *world) IsSendEnabledCoins(context.Context, ...sdk.Coin) error {
	if w.disabled {
		return errSend
	}
	return nil
}

// SendCoins debits before it fails, so that a caller that kept the debit
// would be caught.
func (w *world) SendCoins(ctx context.Context, from, to sdk.AccAddress, amount sdk.Coins) error {
	for _, c := range amount {
		have := w.balance(ctx, from.String(), c.Denom)
		if have.LT(c.Amount) {
			return errSend
		}
		if err := w.balances.Set(ctx, collections.Join(from.String(), c.Denom), have.Sub(c.Amount)); err != nil {
			return err
		}
		if w.failSends {
			return errSend
		}
		if hook := w.onSend; hook != nil {
			w.onSend = nil
			hook(sdk.UnwrapSDKContext(ctx))
		}
		if err := w.balances.Set(ctx, collections.Join(to.String(), c.Denom), w.balance(ctx, to.String(), c.Denom).Add(c.Amount)); err != nil {
			return err
		}
	}
	return nil
}

// FundCommunityPool keeps the pool's ledger beside the balance of its account.
func (w *world) FundCommunityPool(ctx context.Context, amount sdk.Coins, from sdk.AccAddress) error {
	to := pool
	if w.redirect {
		to = stranger
	}
	if err := w.SendCoins(ctx, from, sdk.MustAccAddressFromBech32(to), amount); err != nil {
		return err
	}
	for _, c := range amount {
		if err := w.balances.Set(ctx, collections.Join(poolLedger, c.Denom), w.balance(ctx, poolLedger, c.Denom).Add(c.Amount)); err != nil {
			return err
		}
	}
	return nil
}
func (w *world) SendCoinsFromAccountToModule(context.Context, sdk.AccAddress, string, sdk.Coins) error {
	panic("not used")
}
func (w *world) SendCoinsFromModuleToAccount(context.Context, string, sdk.AccAddress, sdk.Coins) error {
	panic("not used")
}

func (w *world) GetIssuer(_ sdk.Context, id string) (attestation.Issuer, error) {
	i, ok := w.issuers[id]
	if !ok {
		return i, pledgeway.ErrNotFound
	}
	return i, nil
}

func (w *world) Verify(ctx sdk.Context, id string) (attestation.Attestation, attestation.Verification, error) {
	a, ok := w.records[id]
	if !ok {
		return a, attestation.Verification{}, pledgeway.ErrNotFound
	}
	reason := w.invalid[id]
	if reason == "" && a.Statement.Expires.Reached(ctx) {
		reason = attestation.ReasonExpired
	}
	return a, attestation.Verification{Valid: reason == "", Reason: reason}, nil
}

func (w *world) GetVault(sdk.Context, string) (collateral.Vault, error) { panic("not used") }
func (w *world) GetReservation(ctx sdk.Context, id string) (collateral.Reservation, error) {
	r, err := w.reservations.Get(ctx, id)
	if err != nil {
		return r, pledgeway.ErrNotFound
	}
	return r, nil
}
func (w *world) Consume(ctx sdk.Context, q expected.ConsumeRequest) (receipt collateral.ConsumeReceipt, err error) {
	if w.hold {
		return receipt, pledgeway.ErrHeld
	}
	r, err := w.GetReservation(ctx, q.Reservation)
	if err != nil {
		return receipt, err
	}
	if err := pledgeway.ValidateID(q.Operation, 160); err != nil {
		return receipt, err
	}
	if r.State != collateral.ReservationState_RESERVATION_STATE_ACTIVE || r.Handler != q.Handler || r.Vault != q.Vault || r.Beneficiary != q.Beneficiary || q.Principal != funder {
		return receipt, pledgeway.ErrState
	}
	r.Remaining = r.Remaining.Sub(q.Amount)
	r.State = collateral.ReservationState_RESERVATION_STATE_CONSUMED
	if err := w.reservations.Set(ctx, r.Id, r); err != nil {
		return receipt, err
	}
	if err := w.SendCoins(ctx, sdk.MustAccAddressFromBech32(vault), sdk.MustAccAddressFromBech32(q.Beneficiary), sdk.NewCoins(sdk.NewCoin(q.Denom, q.Amount))); err != nil {
		return receipt, err
	}
	return collateral.ConsumeReceipt{
		Reservation: r.Id, Operation: q.Operation, Recipient: q.Beneficiary, Amount: q.Amount, Denom: q.Denom,
		Effect: pledgeway.NewEffect(ctx, "collateral", "consume", r.Id+"/"+q.Operation),
	}, nil
}

type policies struct{ expected.Policy }

func (policies) NamespaceOwner(_ sdk.Context, namespace string) (sdk.AccAddress, error) {
	if namespace == "other" {
		return nil, pledgeway.ErrNotFound
	}
	return sdk.MustAccAddressFromBech32(authority), nil
}

type fixture struct {
	t     testing.TB
	ctx   sdk.Context
	k     *keeper.Keeper
	msgs  types.MsgServer
	query types.QueryServer
	w     *world
	n     int
}

func newFixture(t testing.TB) *fixture {
	t.Helper()
	f := bareFixture(t)
	require.NoError(t, f.k.InitGenesis(f.ctx, *types.DefaultGenesis()))
	for who, amount := range map[string]int64{vault: 10_000_000, servicer: 10_000_000, stranger: 1_000_000} {
		require.NoError(t, f.w.balances.Set(f.ctx, collections.Join(who, denom), sdkmath.NewInt(amount)))
	}
	return f
}

func bareFixture(t testing.TB) *fixture {
	t.Helper()
	keys := map[string]*storetypes.KVStoreKey{types.StoreKey: storetypes.NewKVStoreKey(types.StoreKey), "world": storetypes.NewKVStoreKey("world")}
	cdc := moduletestutil.MakeTestEncodingConfig(obligations.AppModuleBasic{}).Codec
	ctx := testutil.DefaultContextWithKeys(keys, nil, nil).WithChainID(chainID).WithBlockHeight(10).WithBlockTime(time.Unix(1_790_000_000, 0))
	schemas := []string{types.SchemaBuyerApproval, types.SchemaClearedReceipt, types.SchemaConversion}
	w := &world{records: map[string]attestation.Attestation{}, invalid: map[string]string{}, issuers: map[string]attestation.Issuer{
		"ns/buyer": {Id: "ns/buyer", Schemas: schemas[:1]}, "ns/bank": {Id: "ns/bank", Schemas: schemas[1:]}, "ns/bank2": {Id: "ns/bank2", Schemas: schemas[1:]},
	}}
	sb := collections.NewSchemaBuilder(runtime.NewKVStoreService(keys["world"]))
	w.balances = collections.NewMap(sb, collections.NewPrefix(1), "balances", collections.PairKeyCodec(collections.StringKey, collections.StringKey), sdk.IntValue)
	w.reservations = collections.NewMap(sb, collections.NewPrefix(2), "reservations", collections.StringKey, codec.CollValue[collateral.Reservation](cdc))
	_, err := sb.Build()
	require.NoError(t, err)
	k := keeper.NewKeeper(cdc, runtime.NewKVStoreService(keys[types.StoreKey]), w, w, policies{}, w, w, authority)
	return &fixture{t: t, ctx: ctx, k: k, msgs: keeper.NewMsgServerImpl(k), query: keeper.NewQueryServerImpl(k), w: w}
}

// tx runs do the way a transaction would: an error discards every write.
func (f *fixture) tx(do func(sdk.Context) error) error {
	cached, write := f.ctx.CacheContext()
	if err := do(cached); err != nil {
		return err
	}
	write()
	return nil
}

func (f *fixture) next(name string) string { f.n++; return fmt.Sprintf("%s-%d", name, f.n) }

func terms(change ...func(*types.Terms)) types.Terms {
	t := types.Terms{
		Supplier: supplier, Funder: funder, Servicer: servicer, Resolver: resolver, BuyerIssuer: "ns/buyer", ServicerIssuer: "ns/bank",
		Currency: "USD", Face: sdkmath.NewInt(100_000), SettlementDenom: denom, Advance: sdkmath.NewInt(95_000), DueUnixTime: 1_800_000_000,
		TermsHash: bytes.Repeat([]byte{7}, 32), WaterfallVersion: 1, Waterfall: []types.Tier{{Recipient: funder}}, SameUnit: true,
	}
	for _, c := range change {
		c(&t)
	}
	return t
}

// attest records a statement and returns its ID.
func (f *fixture) attest(issuer, schema, subject, corrects string, claims pledgeway.Marshaler, change ...func(*attestation.Statement)) string {
	body, err := claims.Marshal()
	require.NoError(f.t, err)
	s := attestation.Statement{
		ChainId: chainID, Audience: pledgeway.Namespace(issuer), Schema: schema, Subject: subject, Issuer: issuer, KeyId: "k1",
		SourceRecordId: f.next("record"), IssuedUnixTime: 1, Claims: body, Corrects: corrects,
	}
	for _, c := range change {
		c(&s)
	}
	id, err := s.AttestationID()
	require.NoError(f.t, err)
	f.w.records[id] = attestation.Attestation{Id: id, Statement: s, AcceptedHeight: f.ctx.BlockHeight()}
	return id
}

func (f *fixture) receipt(amount int64) string { return f.correction(amount, "") }

func (f *fixture) correction(amount int64, corrects string) string {
	id := f.attest("ns/bank", types.SchemaClearedReceipt, "bank-statement", corrects, &types.ClearedReceipt{Currency: "USD", Amount: sdkmath.NewInt(amount)})
	if corrects != "" {
		f.invalidate(corrects, attestation.ReasonCorrected)
	}
	return id
}

func (f *fixture) invalidate(id, reason string) {
	f.w.invalid[id] = reason
	require.NoError(f.t, f.k.AttestationInvalidated(f.ctx, f.w.records[id], reason))
}

func (f *fixture) approval(id string, change ...func(*types.BuyerApproval)) string {
	o := f.get(id)
	c := types.BuyerApproval{Obligation: id, Commitment: o.Commitment, Supplier: o.Terms.Supplier, SettlementDenom: o.Terms.SettlementDenom, Face: o.Terms.Face, Advance: o.Terms.Advance}
	for _, ch := range change {
		ch(&c)
	}
	return f.attest(o.Terms.BuyerIssuer, types.SchemaBuyerApproval, id, "", &c)
}

func (f *fixture) get(id string) types.Obligation {
	o, err := f.k.GetObligation(f.ctx, id)
	require.NoError(f.t, err)
	return o
}

func (f *fixture) open(id string, change ...func(*types.Terms)) {
	_, err := f.msgs.OpenObligation(f.ctx, &types.MsgOpenObligation{Signer: supplier, Id: id, Terms: terms(change...)})
	require.NoError(f.t, err)
}

func (f *fixture) approve(id string) string {
	a := f.approval(id)
	_, err := f.msgs.Approve(f.ctx, &types.MsgApprove{Signer: stranger, Obligation: id, AttestationId: a})
	require.NoError(f.t, err)
	return a
}

// intent reserves the advance and returns an intent to pay it.
func (f *fixture) intent(id string, change ...func(*intents.IntentDoc, *types.FundPayload)) intents.Intent {
	o := f.get(id)
	reservation := "ns/" + f.next("reservation")
	require.NoError(f.t, f.w.reservations.Set(f.ctx, reservation, collateral.Reservation{
		Id: reservation, Vault: "ns/vault", Denom: denom, Amount: o.Terms.Advance, Remaining: o.Terms.Advance, Beneficiary: supplier,
		Purpose: id, Handler: expected.HandlerFund, State: collateral.ReservationState_RESERVATION_STATE_ACTIVE,
	}))
	p := types.FundPayload{Obligation: id, Vault: "ns/vault", Reservation: reservation, Supplier: supplier, Denom: denom, Amount: o.Terms.Advance, Approval: o.Approval}
	doc := intents.IntentDoc{ChainId: chainID, Principal: funder, Nonce: f.next("nonce"), Denom: denom, Quantity: o.Terms.Advance}
	for _, c := range change {
		c(&doc, &p)
	}
	body, err := p.Marshal()
	require.NoError(f.t, err)
	doc.Payload = body
	return intents.Intent{Id: pledgeway.HashHex([]byte(doc.Nonce)), Doc: doc, Remaining: doc.Quantity, State: intents.IntentState_INTENT_STATE_OPEN}
}

func (f *fixture) fill(i intents.Intent) error {
	return f.tx(func(ctx sdk.Context) error {
		h := f.k.FundHandler()
		if _, err := h.Fill(ctx, i, expected.FillRequest{FillID: "f", Executor: stranger, Quantity: i.Doc.Quantity}); err != nil {
			return err
		}
		return h.Closed(ctx, i)
	})
}

// funded opens, approves and funds an obligation, and returns its approval.
func (f *fixture) funded(id string, change ...func(*types.Terms)) string {
	f.open(id, change...)
	a := f.approve(id)
	i := f.intent(id)
	require.NoError(f.t, f.k.FundHandler().Open(f.ctx, i))
	require.NoError(f.t, f.fill(i))
	return a
}

func to(obligation string, amount int64) types.Allocation {
	return types.Allocation{Obligation: obligation, Amount: sdkmath.NewInt(amount)}
}

func (f *fixture) collect(receipt string, a ...types.Allocation) error {
	return f.tx(func(ctx sdk.Context) error {
		_, err := f.msgs.RecordCollection(ctx, &types.MsgRecordCollection{Servicer: servicer, OperationId: f.next("collect"), AttestationId: receipt, Allocations: a})
		return err
	})
}

func (f *fixture) send(beneficiary string, amount int64) string {
	res, err := f.msgs.Transfer(f.ctx, &types.MsgTransfer{Payer: servicer, OperationId: f.next("send"), Beneficiary: beneficiary, Amount: sdk.NewInt64Coin(denom, amount)})
	require.NoError(f.t, err)
	return res.TransferId
}

func (f *fixture) remit(transfer string, a ...types.Allocation) (closed []string, err error) {
	err = f.tx(func(ctx sdk.Context) error {
		res, err := f.msgs.RecordRemittance(ctx, &types.MsgRecordRemittance{Servicer: servicer, OperationId: f.next("remit"), TransferId: transfer, Allocations: a})
		if err == nil {
			closed = res.Closed
		}
		return err
	})
	return closed, err
}

func (f *fixture) resolve(exception uint64, reverse bool) error {
	return f.tx(func(ctx sdk.Context) error {
		_, err := f.msgs.Resolve(ctx, &types.MsgResolve{Resolver: resolver, OperationId: f.next("resolve"), ExceptionId: exception, Resolution: "agreed", ReverseCollection: reverse})
		return err
	})
}

func (f *fixture) exceptions(id string) []types.Exception {
	res, err := f.query.Exceptions(f.ctx, &types.QueryExceptionsRequest{Obligation: id})
	require.NoError(f.t, err)
	return res.Exceptions
}

func (f *fixture) journal(id string) []types.JournalEntry {
	var all []types.JournalEntry
	require.NoError(f.t, f.k.Entries.Walk(f.ctx, collections.NewPrefixedPairRange[string, uint64](id), func(_ collections.Pair[string, uint64], e types.JournalEntry) (bool, error) {
		all = append(all, e)
		return false, nil
	}))
	return all
}

func (f *fixture) has(who string) int64 { return f.w.balance(f.ctx, who, denom).Int64() }

// check exports the state and validates it, which replays every journal and
// matches every posting with an allocation.
func (f *fixture) check() *types.GenesisState {
	f.t.Helper()
	g, err := f.k.ExportGenesis(f.ctx)
	require.NoError(f.t, err)
	require.NoError(f.t, g.Validate())
	return g
}

func requireState(t testing.TB, f *fixture, id string, state types.ObligationState) {
	t.Helper()
	require.Equal(t, state.String(), f.get(id).State.String())
}

func requireErr(t testing.TB, err error, class *errorsmod.Error, terminal bool) {
	t.Helper()
	require.ErrorIs(t, err, class)
	require.Equal(t, terminal, pledgeway.IsTerminal(err), "%v", err)
}
