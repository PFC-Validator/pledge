package keeper_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	"github.com/cosmos/cosmos-sdk/runtime"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	collateral "github.com/terra-money/core/v2/x/collateral/types"
	"github.com/terra-money/core/v2/x/intents/keeper"
	"github.com/terra-money/core/v2/x/intents/types"
	obligations "github.com/terra-money/core/v2/x/obligations/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

const (
	chainID   = "Pledgeway-1"
	fundType  = "receivables/advance"
	claimType = "guarantees/claim"
	partType  = "receivables/drawdown"
	denom     = "utusd"
	authority = "authority"
)

var errBank = errors.New("bank send failed")

// account is a deterministic key.
type account struct {
	key  *secp256k1.PrivKey
	addr string
}

func newAccount(name string) account {
	key := secp256k1.GenPrivKeyFromSecret([]byte(name))
	return account{key, sdk.AccAddress(key.PubKey().Address()).String()}
}

// owners is an x/policy that only knows namespaces.
type owners struct {
	expected.Policy
	byName map[string]string
}

func (o owners) NamespaceOwner(_ sdk.Context, namespace string) (sdk.AccAddress, error) {
	owner, ok := o.byName[namespace]
	if !ok {
		return nil, pledgeway.ErrNotFound.Wrap(namespace)
	}
	return sdk.AccAddressFromBech32(owner)
}

// ledger is the store the test handlers write to, so that a discarded
// handler write shows.
type ledger struct{ key storetypes.StoreKey }

func (l ledger) get(ctx sdk.Context, key string) sdkmath.Int {
	b := ctx.KVStore(l.key).Get([]byte(key))
	if b == nil {
		return sdkmath.ZeroInt()
	}
	n, _ := sdkmath.NewIntFromString(string(b))
	return n
}

func (l ledger) add(ctx sdk.Context, key string, n sdkmath.Int) {
	ctx.KVStore(l.key).Set([]byte(key), []byte(l.get(ctx, key).Add(n).String()))
}

func (l ledger) dump(ctx sdk.Context) string {
	it := ctx.KVStore(l.key).Iterator(nil, nil)
	defer it.Close()
	out := ""
	for ; it.Valid(); it.Next() {
		out += fmt.Sprintf("%s=%s;", it.Key(), it.Value())
	}
	return out
}

// advance pays the supplier a funding payload names.
type advance struct {
	ledger
	fail, failClosed error
	// during runs inside a fill, after the payment.
	during func(sdk.Context, types.Intent) error
	last   expected.FillRequest
}

func (h *advance) Open(_ sdk.Context, i types.Intent) error {
	var p obligations.FundPayload
	if err := pledgeway.DecodeCanonical(i.Doc.Payload, &p); err != nil {
		return err
	}
	if p.Denom != i.Doc.Denom || !p.Amount.Equal(i.Doc.Quantity) {
		return errors.New("the payload and the intent disagree")
	}
	return nil
}

func (h *advance) Fill(ctx sdk.Context, i types.Intent, req expected.FillRequest) ([]pledgeway.EffectRef, error) {
	var p obligations.FundPayload
	if err := pledgeway.DecodeCanonical(i.Doc.Payload, &p); err != nil {
		return nil, pledgeway.Terminal(err)
	}
	h.last = req
	h.add(ctx, "credit/"+p.Supplier, req.Quantity)
	ctx.EventManager().EmitEvent(sdk.NewEvent("paid"))
	if h.during != nil {
		if err := h.during(ctx, i); err != nil {
			return nil, err
		}
	}
	if h.fail != nil {
		return nil, h.fail
	}
	return []pledgeway.EffectRef{pledgeway.NewEffect(ctx, "bank", "transfer", i.Id+"."+req.FillID)}, nil
}

func (h *advance) Closed(ctx sdk.Context, i types.Intent) error {
	h.add(ctx, "closed/"+i.Id, sdkmath.OneInt())
	return h.failClosed
}

// guarantee is the second publisher's handler. It shares no code with
// advance: another payload, another record and its own rules.
type guarantee struct{ key storetypes.StoreKey }

func (g guarantee) claim(i types.Intent) (collateral.GuaranteePayload, error) {
	var p collateral.GuaranteePayload
	if err := pledgeway.DecodeCanonical(i.Doc.Payload, &p); err != nil {
		return p, err
	}
	if p.ClaimId == "" {
		return p, errors.New("a claim is required")
	}
	return p, nil
}

func (g guarantee) Open(_ sdk.Context, i types.Intent) error {
	_, err := g.claim(i)
	return err
}

func (g guarantee) Fill(ctx sdk.Context, i types.Intent, req expected.FillRequest) ([]pledgeway.EffectRef, error) {
	p, err := g.claim(i)
	if err != nil {
		return nil, pledgeway.Terminal(err)
	}
	ctx.KVStore(g.key).Set([]byte("claim/"+p.ClaimId), []byte(req.Quantity.String()))
	return []pledgeway.EffectRef{pledgeway.NewEffect(ctx, "guarantee", "claim", p.ClaimId)}, nil
}

func (g guarantee) Closed(ctx sdk.Context, i types.Intent) error {
	ctx.KVStore(g.key).Set([]byte("released/"+i.Id), []byte(i.Remaining.String()))
	return nil
}

type fixture struct {
	t     *testing.T
	ctx   sdk.Context
	k     *keeper.Keeper
	msg   types.MsgServer
	query types.QueryServer
	fund  *advance
	books ledger

	publisher, insurer, funder, supplier, servicer, stranger account
	nonces                                                   int
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{
		t: t, publisher: newAccount("publisher"), insurer: newAccount("insurer"), funder: newAccount("funder"),
		supplier: newAccount("supplier"), servicer: newAccount("servicer"), stranger: newAccount("stranger"),
	}
	f.boot()
	require.NoError(t, f.k.InitGenesis(f.ctx, *types.DefaultGenesis()))
	f.register(f.publisher, fundType, expected.HandlerFund, types.FillRule_FILL_RULE_EXACT)
	f.register(f.publisher, partType, expected.HandlerFund, types.FillRule_FILL_RULE_PARTIAL)
	f.register(f.insurer, claimType, expected.HandlerGuarantee, types.FillRule_FILL_RULE_EXACT)
	return f
}

// boot gives the fixture an empty store and a new keeper.
func (f *fixture) boot() {
	own, books := storetypes.NewKVStoreKey(types.StoreKey), storetypes.NewKVStoreKey("books")
	f.ctx = testutil.DefaultContextWithKeys(map[string]*storetypes.KVStoreKey{types.StoreKey: own, "books": books}, nil, nil).
		WithChainID(chainID).WithBlockHeight(10).WithBlockTime(time.Unix(1_000, 0)).WithTxBytes([]byte("tx"))
	cdc := codec.NewProtoCodec(codectypes.NewInterfaceRegistry())
	f.k = keeper.NewKeeper(cdc, runtime.NewKVStoreService(own), owners{byName: map[string]string{
		"receivables": f.publisher.addr, "guarantees": f.insurer.addr,
	}}, authority)
	f.books = ledger{books}
	f.fund = &advance{ledger: f.books}
	f.k.RegisterHandler(expected.HandlerFund, f.fund)
	f.k.RegisterHandler(expected.HandlerGuarantee, guarantee{books})
	f.msg, f.query = keeper.NewMsgServerImpl(f.k), keeper.NewQueryServerImpl(f.k)
}

func schemaOf(name string) string { return "message Payload {} // " + name }

func (f *fixture) register(owner account, name, handler string, rule types.FillRule) {
	f.t.Helper()
	_, err := f.msg.RegisterType(f.ctx, &types.MsgRegisterType{
		Publisher: owner.addr, Name: name, Version: 1, Schema: schemaOf(name), Handler: handler, FillRule: rule,
	})
	require.NoError(f.t, err)
}

func (f *fixture) doc(name string, quantity int64) types.IntentDoc {
	f.t.Helper()
	f.nonces++
	d := types.IntentDoc{
		ChainId: chainID, Type: name, TypeVersion: 1, SchemaHash: pledgeway.Hash([]byte(schemaOf(name))),
		Principal: f.funder.addr, Nonce: fmt.Sprintf("n-%d", f.nonces), Deadline: pledgeway.Deadline{Height: 100},
		Denom: denom, Quantity: sdkmath.NewInt(quantity),
	}
	var err error
	if name == claimType {
		d.Payload, err = (&collateral.GuaranteePayload{Reservation: "guarantees/r1", ClaimId: d.Nonce, Beneficiary: f.supplier.addr}).Marshal()
	} else {
		d.Payload, err = (&obligations.FundPayload{Obligation: "receivables/R1", Supplier: f.supplier.addr, Denom: denom, Amount: d.Quantity}).Marshal()
	}
	require.NoError(f.t, err)
	return d
}

func (f *fixture) sign(by account, submitter string, d types.IntentDoc) *types.MsgSubmitIntent {
	f.t.Helper()
	b, _, err := d.SigningBytes()
	require.NoError(f.t, err)
	sig, err := by.key.Sign(b)
	require.NoError(f.t, err)
	return &types.MsgSubmitIntent{Submitter: submitter, Doc: d, PublicKey: by.key.PubKey().Bytes(), Signature: sig}
}

func (f *fixture) submit(d types.IntentDoc) string {
	f.t.Helper()
	res, err := f.msg.SubmitIntent(f.ctx, f.sign(f.funder, f.servicer.addr, d))
	require.NoError(f.t, err)
	require.False(f.t, res.Existing)
	return res.IntentId
}

func (f *fixture) fill(executor account, id, fillID string, quantity int64) (*types.MsgFillResponse, error) {
	return f.msg.Fill(f.ctx, &types.MsgFill{Executor: executor.addr, IntentId: id, FillId: fillID, Quantity: sdkmath.NewInt(quantity)})
}

func (f *fixture) intent(id string) types.Intent {
	f.t.Helper()
	i, err := f.k.GetIntent(f.ctx, id)
	require.NoError(f.t, err)
	return i
}

func (f *fixture) credit() int64 { return f.books.get(f.ctx, "credit/"+f.supplier.addr).Int64() }

func (f *fixture) closedCalls(id string) int64 { return f.books.get(f.ctx, "closed/"+id).Int64() }

// state is everything stored, for before-and-after comparisons.
func (f *fixture) state() string {
	f.t.Helper()
	g, err := f.k.ExportGenesis(f.ctx)
	require.NoError(f.t, err)
	b, err := json.Marshal(g)
	require.NoError(f.t, err)
	return string(b) + f.books.dump(f.ctx)
}

// refuses checks that do fails with target and changes nothing, although the
// context is not discarded.
func (f *fixture) refuses(target error, terminal bool, do func() error) {
	f.t.Helper()
	before, events := f.state(), len(f.ctx.EventManager().Events())
	err := do()
	require.ErrorIs(f.t, err, target)
	require.Equal(f.t, terminal, pledgeway.IsTerminal(err), err)
	require.Equal(f.t, before, f.state())
	require.Len(f.t, f.ctx.EventManager().Events(), events)
}

func (f *fixture) count(event string) int {
	n := 0
	for _, e := range f.ctx.EventManager().Events() {
		if e.Type == event {
			n++
		}
	}
	return n
}
