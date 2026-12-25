package keeper_test

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	"github.com/cosmos/cosmos-sdk/runtime"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/query"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/attestation/keeper"
	"github.com/terra-money/core/v2/x/attestation/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

const (
	chainID  = "Pledgeway-1"
	buyer    = "pilot/buyer"
	servicer = "pilot/servicer"
	approval = "pledge.buyer_approval/1"
	receipt  = "pledge.cleared_receipt/1"
)

var (
	owner     = account("owner")
	admin     = account("admin")
	recovery  = account("recovery")
	relayer   = account("relayer")
	authority = account("authority")
)

func account(name string) sdk.AccAddress { h := sha256.Sum256([]byte(name)); return h[:20] }

// fakePolicy knows only who owns which namespace.
type fakePolicy struct {
	expected.Policy
	owners map[string]sdk.AccAddress
}

func (p fakePolicy) NamespaceOwner(_ sdk.Context, namespace string) (sdk.AccAddress, error) {
	if o, ok := p.owners[namespace]; ok {
		return o, nil
	}
	return nil, pledgeway.ErrNotFound
}

type call struct{ id, reason string }

// fakeHooks writes each call down. before may fail or misbehave.
type fakeHooks struct {
	k      *keeper.Keeper
	calls  []call
	before func(ctx sdk.Context, a types.Attestation) error
	t      *testing.T
}

func (h *fakeHooks) AttestationInvalidated(ctx sdk.Context, a types.Attestation, reason string) error {
	h.calls = append(h.calls, call{a.Id, reason})
	_, v, err := h.k.Verify(ctx, a.Id)
	require.NoError(h.t, err)
	require.Equal(h.t, types.Verification{Reason: reason}, v, "a hook must already see the record as invalid")
	if h.before != nil {
		return h.before(ctx, a)
	}
	return nil
}

func (h *fakeHooks) take() []call { c := h.calls; h.calls = nil; return c }

type fixture struct {
	t     *testing.T
	ctx   sdk.Context
	k     *keeper.Keeper
	msg   types.MsgServer
	query types.QueryServer
	hooks *fakeHooks
}

func empty(t *testing.T) *fixture {
	t.Helper()
	key := storetypes.NewKVStoreKey(types.StoreKey)
	ctx := testutil.DefaultContext(key, storetypes.NewTransientStoreKey("t")).
		WithChainID(chainID).WithBlockHeight(10).WithBlockTime(time.Unix(1_800_000_000, 0))
	cdc := codec.NewProtoCodec(codectypes.NewInterfaceRegistry())
	policy := fakePolicy{owners: map[string]sdk.AccAddress{"pilot": owner, "other": account("other")}}
	k := keeper.NewKeeper(cdc, runtime.NewKVStoreService(key), policy, authority.String())
	h := &fakeHooks{k: k, t: t}
	k.SetHooks(h)
	return &fixture{t: t, ctx: ctx, k: k, msg: keeper.NewMsgServerImpl(k), query: keeper.NewQueryServerImpl(k), hooks: h}
}

// setup registers a buyer and a servicer with one ed25519 key "k1" each.
func setup(t *testing.T) *fixture {
	t.Helper()
	f := empty(t)
	require.NoError(t, f.k.InitGenesis(f.ctx, *types.DefaultGenesis()))
	require.NoError(t, f.register(buyerIssuer(), edKey("k1", buyer)))
	require.NoError(t, f.register(types.Issuer{
		Id: servicer, Admin: admin.String(), Schemas: []string{receipt, "pledge.cleared_receipt/2"}, Subjects: []string{"pilot/R1", "pilot/R2"},
	}, edKey("k1", servicer)))
	return f
}

func buyerIssuer() types.Issuer {
	return types.Issuer{
		Id: buyer, Admin: admin.String(), Recovery: recovery.String(),
		Schemas: []string{approval}, Subjects: []string{"pilot/R*"},
	}
}

func private(keyID, issuer string) ed25519.PrivateKey {
	seed := sha256.Sum256([]byte(keyID + issuer))
	return ed25519.NewKeyFromSeed(seed[:])
}

func edKey(keyID, issuer string) types.IssuerKey {
	return types.IssuerKey{KeyId: keyID, Type: types.KeyType_KEY_TYPE_ED25519, PublicKey: private(keyID, issuer).Public().(ed25519.PublicKey)}
}

func (f *fixture) register(i types.Issuer, k types.IssuerKey) error {
	_, err := f.msg.RegisterIssuer(f.ctx, &types.MsgRegisterIssuer{Signer: owner.String(), Issuer: i, Key: k})
	return err
}

// statement is the buyer's approval of R1.
func (f *fixture) statement() types.Statement {
	return types.Statement{
		ChainId: chainID, Audience: "pilot", Schema: approval, Subject: "pilot/R1", Issuer: buyer, KeyId: "k1",
		SourceRecordId: "PO-1", IssuedUnixTime: f.ctx.BlockTime().Unix(), Claims: []byte("pay supplier 95000"),
	}
}

// receipt is the servicer's record of a clearance.
func (f *fixture) receipt(id, claims string) types.Statement {
	s := f.statement()
	s.Schema, s.Issuer, s.SourceRecordId, s.Claims = receipt, servicer, id, []byte(claims)
	return s
}

func sign(t *testing.T, s types.Statement) []byte {
	t.Helper()
	b, err := s.SigningBytes()
	require.NoError(t, err)
	return ed25519.Sign(private(s.KeyId, s.Issuer), b)
}

func (f *fixture) relay(s types.Statement, signature []byte) (*types.MsgSubmitAttestationResponse, error) {
	return f.msg.SubmitAttestation(f.ctx, &types.MsgSubmitAttestation{Submitter: relayer.String(), Statement: s, Signature: signature})
}

func (f *fixture) submit(s types.Statement) (*types.MsgSubmitAttestationResponse, error) {
	return f.relay(s, sign(f.t, s))
}

func (f *fixture) accept(s types.Statement) string {
	f.t.Helper()
	r, err := f.submit(s)
	require.NoError(f.t, err)
	require.False(f.t, r.Existing)
	return r.Id
}

func (f *fixture) reason(id string, height int64) string {
	f.t.Helper()
	_, v, err := f.k.VerifyAt(f.ctx, id, height)
	require.NoError(f.t, err)
	require.Equal(f.t, v.Reason == "", v.Valid)
	return v.Reason
}

func (f *fixture) now(id string) string { return f.reason(id, f.ctx.BlockHeight()) }

// next ends the block and starts the one after it, six seconds later.
func (f *fixture) next() {
	f.t.Helper()
	require.NoError(f.t, f.k.EndBlocker(f.ctx))
	f.ctx = f.ctx.WithBlockHeight(f.ctx.BlockHeight() + 1).WithBlockTime(f.ctx.BlockTime().Add(6 * time.Second)).
		WithEventManager(sdk.NewEventManager())
}

func (f *fixture) rotate(issuer string, key types.IssuerKey, retire string) error {
	_, err := f.msg.RotateKey(f.ctx, &types.MsgRotateKey{Signer: admin.String(), Issuer: issuer, NewKey: key, RetireKeyId: retire})
	return err
}

func (f *fixture) report(issuer, key string, height int64) error {
	_, err := f.msg.ReportKey(f.ctx, &types.MsgReportKey{Signer: admin.String(), Issuer: issuer, KeyId: key, CompromisedHeight: height})
	return err
}

func (f *fixture) revoke(signer sdk.AccAddress, id, reason string) error {
	_, err := f.msg.Revoke(f.ctx, &types.MsgRevoke{Signer: signer.String(), AttestationId: id, Reason: reason})
	return err
}

func (f *fixture) events(name string) (found []sdk.Event) {
	for _, e := range f.ctx.EventManager().Events() {
		if e.Type == name {
			found = append(found, e)
		}
	}
	return found
}

// The builder below follows the documented rule alone: domain, zero byte,
// then fields in ascending order, empty ones left out, the embedded deadline
// always written.

func varint(v uint64) []byte {
	var out []byte
	for v >= 0x80 {
		out = append(out, byte(v)|0x80)
		v >>= 7
	}
	return append(out, byte(v))
}

func textField(number byte, text string) []byte {
	if text == "" {
		return nil
	}
	return append(append([]byte{number<<3 | 2}, varint(uint64(len(text)))...), text...)
}

func intField(number byte, v int64) []byte {
	if v == 0 {
		return nil
	}
	return append([]byte{number << 3}, varint(uint64(v))...)
}

func bytesByHand(s types.Statement) []byte {
	out := append([]byte("pledge.attestation.v1.Statement"), 0)
	for n, text := range []string{s.ChainId, s.Audience, s.Schema, s.Subject, s.Issuer, s.KeyId, s.SourceRecordId} {
		out = append(out, textField(byte(n+1), text)...)
	}
	out = append(out, intField(8, s.IssuedUnixTime)...)
	deadline := append(intField(1, s.Expires.Height), intField(2, s.Expires.UnixTime)...)
	out = append(append(out, 9<<3|2, byte(len(deadline))), deadline...)
	out = append(out, textField(10, string(s.Claims))...)
	return append(out, textField(11, s.Corrects)...)
}

func TestSigningBytesByHand(t *testing.T) {
	f := setup(t)
	full := f.statement()
	full.Expires = pledgeway.Deadline{Height: 300, UnixTime: 1_900_000_000}
	full.Claims = []byte(strings.Repeat("c", 300))
	full.Corrects = strings.Repeat("ab", 32)
	heightOnly := f.statement()
	heightOnly.Expires.Height = 20

	for name, s := range map[string]types.Statement{"plain": f.statement(), "full": full, "height": heightOnly, "empty": {}} {
		t.Run(name, func(t *testing.T) {
			unkeyed := s
			unkeyed.KeyId = ""
			digest := sha256.Sum256(bytesByHand(unkeyed))
			r, err := f.query.SigningBytes(f.ctx, &types.QuerySigningBytesRequest{Statement: s})
			require.NoError(t, err)
			require.Equal(t, bytesByHand(s), r.SigningBytes)
			require.Equal(t, hex.EncodeToString(digest[:]), r.Id)
		})
	}

	// One case is literal, so that no helper stands between it and the rule.
	small := types.Statement{ChainId: "c", Audience: "a", KeyId: "k", IssuedUnixTime: 300, Claims: []byte{0xff}}
	b, err := small.SigningBytes()
	require.NoError(t, err)
	require.Equal(t, append([]byte("pledge.attestation.v1.Statement\x00"),
		0x0a, 1, 'c', 0x12, 1, 'a', 0x32, 1, 'k', 0x40, 0xac, 0x02, 0x4a, 0, 0x52, 1, 0xff), b)

	// A signature over the hand-made bytes is accepted.
	s := f.statement()
	r, err := f.relay(s, ed25519.Sign(private("k1", buyer), bytesByHand(s)))
	require.NoError(t, err)
	require.False(t, r.Existing)
}

func TestApprovalIsBoundToItsTerms(t *testing.T) {
	f := setup(t)
	s := f.statement()
	signature := sign(t, s)
	id := f.accept(s)

	q, err := f.query.Attestation(f.ctx, &types.QueryAttestationRequest{Id: id})
	require.NoError(t, err)
	require.Equal(t, types.Attestation{Id: id, Statement: s, Signature: signature, Submitter: relayer.String(), AcceptedHeight: 10}, q.Attestation)
	require.Empty(t, f.now(id))
	require.Len(t, f.events(types.EventEvidenceAccepted), 1)

	// The same signature serves no other terms.
	for name, change := range map[string]func(*types.Statement){
		"payee":     func(s *types.Statement) { s.Claims = []byte("pay thief 95000") },
		"subject":   func(s *types.Statement) { s.Subject = "pilot/R2" },
		"source":    func(s *types.Statement) { s.SourceRecordId = "PO-2" },
		"chain":     func(s *types.Statement) { s.ChainId = "Pledgeway-2" },
		"namespace": func(s *types.Statement) { s.Audience = "other" },
		"issuer":    func(s *types.Statement) { s.Issuer = servicer },
		"expiry":    func(s *types.Statement) { s.Expires.Height = 1_000 },
	} {
		t.Run(name, func(t *testing.T) {
			changed := s
			change(&changed)
			_, err := f.relay(changed, signature)
			require.Error(t, err)
		})
	}
	require.Empty(t, f.now(id))
	all, err := f.query.AttestationsBySubject(f.ctx, &types.QueryAttestationsBySubjectRequest{Audience: "pilot", Subject: "pilot/R1"})
	require.NoError(t, err)
	require.Len(t, all.Attestations, 1)
}

func TestSubmitRefusals(t *testing.T) {
	f := setup(t)
	now := f.ctx.BlockTime().Unix()
	for name, c := range map[string]struct {
		change func(*types.Statement)
		want   error
	}{
		"other chain":        {func(s *types.Statement) { s.ChainId = "Pledgeway-2" }, pledgeway.ErrEvidence},
		"foreign audience":   {func(s *types.Statement) { s.Audience = "other" }, pledgeway.ErrUnauthorized},
		"unknown namespace":  {func(s *types.Statement) { s.Audience, s.Issuer = "nobody", "nobody/buyer" }, pledgeway.ErrNotFound},
		"unknown issuer":     {func(s *types.Statement) { s.Issuer = "pilot/ghost" }, pledgeway.ErrNotFound},
		"unknown key":        {func(s *types.Statement) { s.KeyId = "k9" }, pledgeway.ErrNotFound},
		"schema":             {func(s *types.Statement) { s.Schema = receipt }, pledgeway.ErrUnauthorized},
		"schema version":     {func(s *types.Statement) { s.Schema = "pledge.buyer_approval/2" }, pledgeway.ErrUnauthorized},
		"subject":            {func(s *types.Statement) { s.Subject = "pilot/X1" }, pledgeway.ErrUnauthorized},
		"wildcard subject":   {func(s *types.Statement) { s.Subject = "pilot/R*" }, nil},
		"expired at height":  {func(s *types.Statement) { s.Expires.Height = 10 }, pledgeway.ErrExpired},
		"expired at time":    {func(s *types.Statement) { s.Expires.UnixTime = now }, pledgeway.ErrExpired},
		"claims too long":    {func(s *types.Statement) { s.Claims = make([]byte, 4_097) }, pledgeway.ErrLimit},
		"dated ahead":        {func(s *types.Statement) { s.IssuedUnixTime = now + types.MaxClockSkewSeconds + 1 }, pledgeway.ErrEvidence},
		"undated":            {func(s *types.Statement) { s.IssuedUnixTime = 0 }, nil},
		"no source":          {func(s *types.Statement) { s.SourceRecordId = "" }, nil},
		"source with space":  {func(s *types.Statement) { s.SourceRecordId = "PO 1" }, nil},
		"negative expiry":    {func(s *types.Statement) { s.Expires.Height = -1 }, nil},
		"corrects nothing":   {func(s *types.Statement) { s.Corrects = strings.Repeat("ab", 32) }, pledgeway.ErrNotFound},
		"malformed corrects": {func(s *types.Statement) { s.Corrects = "AB" }, nil},
	} {
		t.Run(name, func(t *testing.T) {
			s := f.statement()
			c.change(&s)
			_, err := f.submit(s)
			require.Error(t, err)
			if c.want != nil {
				require.ErrorIs(t, err, c.want)
			}
		})
	}
	g, err := f.k.ExportGenesis(f.ctx)
	require.NoError(t, err)
	require.Empty(t, g.Attestations, "a refusal must write nothing")

	edge := f.statement()
	edge.IssuedUnixTime = now + types.MaxClockSkewSeconds
	edge.Expires = pledgeway.Deadline{Height: 11, UnixTime: now + 1}
	edge.Claims = make([]byte, 4_096)
	f.accept(edge)
}

func TestExactRetryAndConflict(t *testing.T) {
	f := setup(t)
	s := f.receipt("BANK:2026/77", "100000")
	id := f.accept(s)
	require.NoError(t, f.rotate(servicer, edKey("k2", servicer), "k1"))
	f.next()

	// Neither a new relayer, a retired key nor a second signature makes a
	// second record.
	second := s
	second.KeyId = "k2"
	for _, retry := range []types.Statement{s, second} {
		r, err := f.submit(retry)
		require.NoError(t, err)
		require.Equal(t, types.MsgSubmitAttestationResponse{Id: id, Existing: true}, *r)
	}
	a, err := f.k.GetAttestation(f.ctx, id)
	require.NoError(t, err)
	require.Equal(t, s, a.Statement)
	require.EqualValues(t, 10, a.AcceptedHeight)
	_, err = f.relay(s, make([]byte, 64))
	require.ErrorIs(t, err, pledgeway.ErrUnauthorized)

	// Other content under the source identity conflicts, also when it comes
	// under a newer version of the schema.
	other := second
	other.Claims = []byte("100001")
	_, err = f.submit(other)
	require.ErrorIs(t, err, pledgeway.ErrConflict)
	other = second
	other.Schema = "pledge.cleared_receipt/2"
	_, err = f.submit(other)
	require.ErrorIs(t, err, pledgeway.ErrConflict)
	require.Empty(t, f.hooks.take())
}

func TestCorrection(t *testing.T) {
	f := setup(t)
	first := f.receipt("77", "100000")
	id1 := f.accept(first)
	f.next()

	correct := func(corrects, claims string) types.Statement {
		s := f.receipt("77", claims)
		s.Corrects = corrects
		return s
	}
	for name, change := range map[string]func(*types.Statement){
		"other source":  func(s *types.Statement) { s.SourceRecordId = "78" },
		"other subject": func(s *types.Statement) { s.Subject = "pilot/R2" },
	} {
		s := correct(id1, "60000")
		change(&s)
		_, err := f.submit(s)
		require.Error(t, err, name)
	}

	id2 := f.accept(correct(id1, "60000"))
	require.NotEqual(t, id1, id2)
	require.Equal(t, []call{{id1, types.ReasonCorrected}}, f.hooks.take())
	require.Len(t, f.events(types.EventEvidenceRevoked), 1)
	require.Equal(t, types.ReasonCorrected, f.now(id1))
	require.Empty(t, f.reason(id1, 10))
	require.Empty(t, f.now(id2))
	require.Equal(t, types.ReasonNotYetAccepted, f.reason(id2, 10))

	// A record is corrected once, and the chain can only grow at its end.
	_, err := f.submit(correct(id1, "50000"))
	require.ErrorIs(t, err, pledgeway.ErrConflict)
	r, err := f.submit(first)
	require.NoError(t, err)
	require.True(t, r.Existing)
	require.Equal(t, types.ReasonCorrected, f.now(id1))
	require.ErrorIs(t, f.revoke(admin, id1, ""), pledgeway.ErrState)

	// Back to the first amount is a new record, not the old one again.
	id3 := f.accept(correct(id2, "100000"))
	require.NotEqual(t, id1, id3)
	require.Equal(t, []call{{id2, types.ReasonCorrected}}, f.hooks.take())
	q, err := f.query.AttestationBySource(f.ctx, &types.QueryAttestationBySourceRequest{Issuer: servicer, Family: "pledge.cleared_receipt", SourceRecordId: "77"})
	require.NoError(t, err)
	require.Equal(t, id3, q.Attestation.Id)
	old, err := f.k.GetAttestation(f.ctx, id1)
	require.NoError(t, err)
	require.Equal(t, id2, old.CorrectedBy)
	require.Equal(t, []byte("100000"), old.Statement.Claims)
}

func TestRevoke(t *testing.T) {
	f := setup(t)
	id := f.accept(f.statement())
	f.next()
	require.ErrorIs(t, f.revoke(owner, id, "x"), pledgeway.ErrUnauthorized)
	require.ErrorIs(t, f.revoke(relayer, id, "x"), pledgeway.ErrUnauthorized)
	require.ErrorIs(t, f.revoke(admin, strings.Repeat("ab", 32), "x"), pledgeway.ErrNotFound)
	require.ErrorIs(t, f.revoke(admin, id, strings.Repeat("x", types.MaxReasonLength+1)), pledgeway.ErrLimit)
	require.Error(t, f.revoke(admin, id, "\xff"))
	require.Empty(t, f.now(id))

	require.NoError(t, f.revoke(recovery, id, "order cancelled"))
	require.Equal(t, types.ReasonRevoked, f.now(id))
	require.Empty(t, f.reason(id, 10))
	require.Equal(t, []call{{id, types.ReasonRevoked}}, f.hooks.take())

	require.NoError(t, f.revoke(admin, id, "order cancelled"))
	require.ErrorIs(t, f.revoke(admin, id, "another"), pledgeway.ErrConflict)
	require.Empty(t, f.hooks.take())
	require.Len(t, f.events(types.EventEvidenceRevoked), 1)

	for _, h := range []int64{-1, 0, 12} {
		_, _, err := f.k.VerifyAt(f.ctx, id, h)
		require.Error(t, err)
	}
	require.Equal(t, types.ReasonNotYetAccepted, f.reason(id, 9))

	// A withdrawn fact can be stated again. Consumers were told already.
	again := f.statement()
	again.Corrects = id
	require.Empty(t, f.now(f.accept(again)))
	require.Empty(t, f.hooks.take())
	require.Equal(t, types.ReasonRevoked, f.now(id))
}

func TestHookFailureCannotStopARevocation(t *testing.T) {
	for name, hook := range map[string]func(sdk.Context, types.Attestation) error{
		"error": func(sdk.Context, types.Attestation) error { return errors.New("consumer is broken") },
		"panic": func(sdk.Context, types.Attestation) error { panic("consumer is broken") },
		"gas": func(ctx sdk.Context, _ types.Attestation) error {
			ctx.GasMeter().ConsumeGas(types.HookGasLimit+1, "loop")
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			id := f.accept(f.statement())
			f.hooks.before = func(ctx sdk.Context, a types.Attestation) error {
				ctx.EventManager().EmitEvent(sdk.NewEvent("consumer"))
				require.NoError(t, f.k.Params.Set(ctx, types.Ceilings()))
				return hook(ctx, a)
			}
			require.NoError(t, f.revoke(admin, id, "stop"))
			require.Equal(t, types.ReasonRevoked, f.now(id))
			require.Len(t, f.events(types.EventHookFailed), 1)
			require.Empty(t, f.events("consumer"))
			params, err := f.k.Params.Get(f.ctx)
			require.NoError(t, err)
			require.Equal(t, types.DefaultParams(), params, "a failed hook must leave no writes")
		})
	}
}

func TestHookWritesAndGasAreKept(t *testing.T) {
	f := setup(t)
	id := f.accept(f.statement())
	f.hooks.before = func(ctx sdk.Context, _ types.Attestation) error {
		ctx.GasMeter().ConsumeGas(500_000, "work")
		ctx.EventManager().EmitEvent(sdk.NewEvent("consumer"))
		return f.k.Params.Set(ctx, types.Ceilings())
	}
	before := f.ctx.GasMeter().GasConsumed()
	require.NoError(t, f.revoke(admin, id, ""))
	require.Greater(t, f.ctx.GasMeter().GasConsumed()-before, uint64(500_000))
	require.Len(t, f.events("consumer"), 1)
	params, err := f.k.Params.Get(f.ctx)
	require.NoError(t, err)
	require.Equal(t, types.Ceilings(), params)
}

func TestRotation(t *testing.T) {
	f := setup(t)
	id := f.accept(f.statement())
	f.next()
	_, err := f.msg.RotateKey(f.ctx, &types.MsgRotateKey{Signer: owner.String(), Issuer: buyer, NewKey: edKey("k2", buyer)})
	require.ErrorIs(t, err, pledgeway.ErrUnauthorized)

	supplied := edKey("k2", buyer)
	supplied.Issuer, supplied.ValidFromHeight, supplied.RetiredHeight, supplied.CompromisedHeight = servicer, 1, 2, 3
	require.NoError(t, f.rotate(buyer, supplied, "k1"))
	k2, err := f.k.GetKey(f.ctx, buyer, "k2")
	require.NoError(t, err)
	want := edKey("k2", buyer)
	want.Issuer, want.ValidFromHeight = buyer, 11
	require.Equal(t, want, k2)

	// The retired key signs nothing new, in this very block, while what it
	// signed stands.
	s := f.statement()
	s.SourceRecordId = "PO-2"
	_, err = f.submit(s)
	require.ErrorIs(t, err, pledgeway.ErrUnauthorized)
	s.KeyId = "k2"
	f.accept(s)
	require.Empty(t, f.reason(id, 10))
	require.Empty(t, f.now(id))

	require.NoError(t, f.rotate(buyer, edKey("k2", buyer), "k1"), "an exact retry")
	require.Len(t, f.events(types.EventIssuerChanged), 1)

	// IDs and keys are never used again.
	reused := edKey("k3", buyer)
	reused.KeyId = "k1"
	require.ErrorIs(t, f.rotate(buyer, reused, ""), pledgeway.ErrConflict)
	require.ErrorIs(t, f.rotate(buyer, edKey("k1", buyer), ""), pledgeway.ErrConflict)
	renamed := edKey("k1", buyer)
	renamed.KeyId = "k3"
	require.ErrorIs(t, f.rotate(buyer, renamed, ""), pledgeway.ErrConflict)
	require.ErrorIs(t, f.rotate(buyer, edKey("k3", buyer), "k1"), pledgeway.ErrState)
	require.ErrorIs(t, f.rotate(buyer, edKey("k3", buyer), "k8"), pledgeway.ErrNotFound)
	require.Error(t, f.rotate(buyer, edKey("k3", buyer), "k3"))

	// Another issuer may use the same key ID and the same key.
	require.NoError(t, f.rotate(servicer, renamed, ""))

	q, err := f.query.Issuer(f.ctx, &types.QueryIssuerRequest{Id: buyer})
	require.NoError(t, err)
	require.Len(t, q.Keys, 2)
	require.EqualValues(t, 11, q.Keys[0].RetiredHeight)
}

func TestSecp256k1(t *testing.T) {
	f := setup(t)
	priv := secp256k1.GenPrivKeyFromSecret([]byte("buyer"))
	require.NoError(t, f.rotate(buyer, types.IssuerKey{KeyId: "s1", Type: types.KeyType_KEY_TYPE_SECP256K1, PublicKey: priv.PubKey().Bytes()}, ""))
	s := f.statement()
	s.KeyId = "s1"
	signature, err := priv.Sign(bytesByHand(s))
	require.NoError(t, err)
	_, err = f.relay(s, signature[:63])
	require.ErrorIs(t, err, pledgeway.ErrUnauthorized)
	r, err := f.relay(s, signature)
	require.NoError(t, err)
	require.Empty(t, f.now(r.Id))
}

func TestRegisterIssuer(t *testing.T) {
	f := setup(t)
	key := edKey("k1", buyer)
	require.NoError(t, f.register(buyerIssuer(), key), "an exact retry")
	require.Len(t, f.events(types.EventIssuerChanged), 2)
	wider := buyerIssuer()
	wider.Subjects = []string{"*"}
	require.ErrorIs(t, f.register(wider, key), pledgeway.ErrConflict)
	require.ErrorIs(t, f.register(buyerIssuer(), edKey("k2", buyer)), pledgeway.ErrConflict)

	_, err := f.msg.RegisterIssuer(f.ctx, &types.MsgRegisterIssuer{Signer: admin.String(), Issuer: buyerIssuer(), Key: key})
	require.ErrorIs(t, err, pledgeway.ErrUnauthorized)

	for name, change := range map[string]func(*types.Issuer, *types.IssuerKey){
		"foreign namespace": func(i *types.Issuer, _ *types.IssuerKey) { i.Id = "other/x" },
		"no namespace":      func(i *types.Issuer, _ *types.IssuerKey) { i.Id = "x" },
		"no admin":          func(i *types.Issuer, _ *types.IssuerKey) { i.Admin = "" },
		"bad recovery":      func(i *types.Issuer, _ *types.IssuerKey) { i.Recovery = "x" },
		"no schemas":        func(i *types.Issuer, _ *types.IssuerKey) { i.Schemas = nil },
		"no version":        func(i *types.Issuer, _ *types.IssuerKey) { i.Schemas = []string{"family"} },
		"schema twice":      func(i *types.Issuer, _ *types.IssuerKey) { i.Schemas = []string{approval, approval} },
		"no subjects":       func(i *types.Issuer, _ *types.IssuerKey) { i.Subjects = nil },
		"wildcard inside":   func(i *types.Issuer, _ *types.IssuerKey) { i.Subjects = []string{"pilot/*/R1"} },
		"two wildcards":     func(i *types.Issuer, _ *types.IssuerKey) { i.Subjects = []string{"pilot/**"} },
		"list too long":     func(i *types.Issuer, _ *types.IssuerKey) { i.Subjects = make([]string, 33) },
		"no key ID":         func(_ *types.Issuer, k *types.IssuerKey) { k.KeyId = "" },
		"no key type":       func(_ *types.Issuer, k *types.IssuerKey) { k.Type = 0 },
		"wrong key type":    func(_ *types.Issuer, k *types.IssuerKey) { k.Type = types.KeyType_KEY_TYPE_SECP256K1 },
		"short key":         func(_ *types.Issuer, k *types.IssuerKey) { k.PublicKey = k.PublicKey[:31] },
		// Anyone can sign for the identity point and the other low orders.
		"identity key": func(_ *types.Issuer, k *types.IssuerKey) { k.PublicKey = append([]byte{1}, make([]byte, 31)...) },
		"order 4 key":  func(_ *types.Issuer, k *types.IssuerKey) { k.PublicKey = make([]byte, 32) },
	} {
		t.Run(name, func(t *testing.T) {
			i, k := buyerIssuer(), edKey("k1", buyer)
			i.Id = "pilot/new"
			change(&i, &k)
			require.Error(t, f.register(i, k))
			_, err := f.k.GetIssuer(f.ctx, "pilot/new")
			require.ErrorIs(t, err, pledgeway.ErrNotFound)
		})
	}
}

func TestReportKey(t *testing.T) {
	f := setup(t)
	var ids []string
	for h := range 4 {
		ids = append(ids, f.accept(f.receipt(fmt.Sprint(h), "1")))
		f.next()
	}
	require.NoError(t, f.revoke(admin, ids[3], ""))
	f.hooks.take()

	_, err := f.msg.ReportKey(f.ctx, &types.MsgReportKey{Signer: owner.String(), Issuer: servicer, KeyId: "k1", CompromisedHeight: 12})
	require.ErrorIs(t, err, pledgeway.ErrUnauthorized)
	require.Error(t, f.report(servicer, "k1", 0))
	require.Error(t, f.report(servicer, "k1", 15), "a future height")
	require.ErrorIs(t, f.report(servicer, "k9", 12), pledgeway.ErrNotFound)

	require.NoError(t, f.report(servicer, "k1", 12))
	require.Equal(t, []call{{ids[2], types.ReasonKeyCompromised}}, f.hooks.take(), "the revoked record was told before")
	require.Empty(t, f.now(ids[0]))
	require.Empty(t, f.now(ids[1]))
	require.Equal(t, types.ReasonKeyCompromised, f.now(ids[2]))
	require.Equal(t, types.ReasonKeyCompromised, f.reason(ids[2], 12), "never the issuer's own statement")
	require.Equal(t, types.ReasonRevoked, f.now(ids[3]))

	_, err = f.submit(f.receipt("new", "1"))
	require.ErrorIs(t, err, pledgeway.ErrUnauthorized)

	// Only earlier, and each record once.
	require.ErrorIs(t, f.report(servicer, "k1", 13), pledgeway.ErrState)
	require.NoError(t, f.report(servicer, "k1", 12))
	require.Empty(t, f.hooks.take())
	require.NoError(t, f.report(servicer, "k1", 11))
	require.Equal(t, []call{{ids[1], types.ReasonKeyCompromised}}, f.hooks.take())
	require.NoError(t, f.revoke(admin, ids[1], "also"))
	require.Empty(t, f.hooks.take())

	// The issuer restates the fact with a new key.
	require.NoError(t, f.rotate(servicer, edKey("k2", servicer), "k1"))
	again := f.receipt("2", "1")
	again.KeyId, again.Corrects = "k2", ids[2]
	require.Empty(t, f.now(f.accept(again)))
	require.Empty(t, f.hooks.take())
}

func TestReportIsPagedOverBlocks(t *testing.T) {
	f := setup(t)
	const n = types.SweepTxRecords + types.SweepBlockRecords + 30
	var ids []string
	for i := range n {
		ids = append(ids, f.accept(f.receipt(fmt.Sprint(i), "1")))
		if i%10 == 9 {
			f.next()
		}
	}
	require.NoError(t, f.report(servicer, "k1", 12)) // the first 20 stand
	calls := f.hooks.take()
	require.Len(t, calls, types.SweepTxRecords)
	require.Equal(t, types.ReasonKeyCompromised, f.now(ids[20]), "not told yet, but already invalid")

	// A record that is still waiting is told for the first reason it gets.
	require.NoError(t, f.revoke(admin, ids[25], "stop"))
	require.Equal(t, []call{{ids[25], types.ReasonRevoked}}, f.hooks.take())

	// The report moves earlier while the sweep is under way, and the state
	// moves to a new chain in the middle.
	require.NoError(t, f.report(servicer, "k1", 11))
	calls = append(calls, f.hooks.take()...)
	require.Len(t, calls, 2*types.SweepTxRecords)
	g, err := f.k.ExportGenesis(f.ctx)
	require.NoError(t, err)
	require.Len(t, g.KeySweeps, 1)
	moved := empty(t)
	moved.ctx = moved.ctx.WithBlockHeight(f.ctx.BlockHeight()).WithBlockTime(f.ctx.BlockTime())
	require.NoError(t, moved.k.InitGenesis(moved.ctx, *g))
	f = moved

	f.next()
	require.Len(t, f.hooks.calls, types.SweepBlockRecords-1, "the revoked record is visited and not told again")
	f.next()
	f.next()
	calls = append(calls, f.hooks.take()...)
	told := map[string]int{ids[25]: 1}
	for _, c := range calls {
		require.Equal(t, types.ReasonKeyCompromised, c.reason)
		told[c.id]++
	}
	for i, id := range ids {
		if i < 10 {
			require.Zero(t, told[id])
			require.Empty(t, f.now(id))
		} else {
			require.Equal(t, 1, told[id], "record %d", i)
		}
	}
	g, err = f.k.ExportGenesis(f.ctx)
	require.NoError(t, err)
	require.Empty(t, g.KeySweeps)
}

func TestReportIsBoundedByGas(t *testing.T) {
	f := setup(t)
	for i := range 12 {
		f.accept(f.receipt(fmt.Sprint(i), "1"))
	}
	f.hooks.before = func(ctx sdk.Context, _ types.Attestation) error {
		ctx.GasMeter().ConsumeGas(types.HookGasLimit-100_000, "work")
		return nil
	}
	require.NoError(t, f.report(servicer, "k1", 10))
	require.Len(t, f.hooks.calls, 2)
	f.next()
	require.Len(t, f.hooks.calls, 12)
}

func TestExpiryAtPastHeights(t *testing.T) {
	f := setup(t)
	byTime := f.statement()
	byTime.Expires.UnixTime = f.ctx.BlockTime().Unix() + 7 // reached in block 12
	byHeight := f.statement()
	byHeight.SourceRecordId, byHeight.Expires.Height = "PO-2", 12
	later := f.statement()
	later.SourceRecordId, later.Expires.UnixTime = "PO-3", f.ctx.BlockTime().Unix()+24 // block 14 exactly
	a, b, c := f.accept(byTime), f.accept(byHeight), f.accept(later)

	check := func() {
		for _, id := range []string{a, b} {
			require.Empty(t, f.reason(id, 11))
			require.Equal(t, types.ReasonExpired, f.reason(id, 12))
		}
		require.Empty(t, f.reason(c, 12))
	}
	f.next()
	require.Empty(t, f.now(a))
	f.next()
	check()
	for range 4 {
		f.next()
		check()
	}
	require.Empty(t, f.reason(c, 13))
	require.Equal(t, types.ReasonExpired, f.reason(c, 14))
	g, err := f.k.ExportGenesis(f.ctx)
	require.NoError(t, err)
	require.Len(t, g.ExpiryMarks, 2)
	require.Empty(t, f.hooks.take(), "expiry is not an invalidation")

	// A consumer that relied on it in time still hears about a revocation.
	require.NoError(t, f.revoke(admin, a, "late"))
	require.Equal(t, []call{{a, types.ReasonRevoked}}, f.hooks.take())
}

func TestQueriesArePaged(t *testing.T) {
	f := setup(t)
	require.NoError(t, f.k.Params.Set(f.ctx, types.Params{MaxClaimsBytes: 100, MaxIdLength: 64, MaxListLength: 8, MaxPageSize: 2}))
	want := []string{}
	for i := range 5 {
		want = append(want, f.accept(f.receipt(fmt.Sprint(i), "1")))
		f.next()
	}
	var got []string
	page := &query.PageRequest{Limit: 1_000}
	for {
		r, err := f.query.AttestationsBySubject(f.ctx, &types.QueryAttestationsBySubjectRequest{Audience: "pilot", Subject: "pilot/R1", Pagination: page})
		require.NoError(t, err)
		require.LessOrEqual(t, len(r.Attestations), 2)
		for _, a := range r.Attestations {
			got = append(got, a.Id)
		}
		if len(r.Pagination.NextKey) == 0 {
			break
		}
		page = &query.PageRequest{Key: r.Pagination.NextKey}
	}
	require.Equal(t, want, got)
	for _, p := range []*query.PageRequest{{Offset: 1}, {CountTotal: true}} {
		_, err := f.query.AttestationsBySubject(f.ctx, &types.QueryAttestationsBySubjectRequest{Audience: "pilot", Subject: "pilot/R1", Pagination: p})
		require.Error(t, err)
	}
}

func TestUpdateParams(t *testing.T) {
	f := setup(t)
	p := types.Params{MaxClaimsBytes: 10, MaxIdLength: 10, MaxListLength: 1, MaxPageSize: 1}
	_, err := f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: admin.String(), Params: p})
	require.ErrorIs(t, err, pledgeway.ErrUnauthorized)
	_, err = f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: authority.String()})
	require.Error(t, err)
	id := f.accept(f.statement())
	_, err = f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: authority.String(), Params: p})
	require.NoError(t, err)

	// Lower limits stop new records only: old ones can be revoked and moved.
	require.NoError(t, f.revoke(admin, id, "a longer reason than ten"))
	g, err := f.k.ExportGenesis(f.ctx)
	require.NoError(t, err)
	m := f.moved(t)
	require.NoError(t, m.k.InitGenesis(m.ctx, *g))
}
