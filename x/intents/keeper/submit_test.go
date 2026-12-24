package keeper_test

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"math/big"
	"strings"
	"testing"

	sdkmath "cosmossdk.io/math"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

// The encoders below are what a client in another language writes from the
// published rules. They use nothing generated.
func varintField(n int, v uint64) []byte {
	return binary.AppendUvarint(binary.AppendUvarint(nil, uint64(n)<<3), v)
}

func bytesField(n int, b []byte) []byte {
	return append(binary.AppendUvarint(binary.AppendUvarint(nil, uint64(n)<<3|2), uint64(len(b))), b...)
}

func join(parts ...[]byte) (out []byte) {
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

func TestSigningBytesByHand(t *testing.T) {
	f := newFixture(t)
	d := f.doc(fundType, 95_000)
	d.NotBeforeUnixTime = 500
	d.Deadline = pledgeway.Deadline{Height: 300, UnixTime: 70_000}
	d.Executors = []string{f.servicer.addr, f.stranger.addr}

	schemaHash := sha256.Sum256([]byte(schemaOf(fundType)))
	byHand := join([]byte("pledge.intents.v1.IntentDoc\x00"),
		bytesField(1, []byte("Pledgeway-1")),
		bytesField(2, []byte("receivables/advance")),
		varintField(3, 1),
		bytesField(4, schemaHash[:]),
		bytesField(5, []byte(f.funder.addr)),
		bytesField(6, []byte(d.Nonce)),
		varintField(7, 500),
		bytesField(8, join(varintField(1, 300), varintField(2, 70_000))),
		bytesField(9, []byte("utusd")),
		bytesField(10, []byte("95000")),
		bytesField(11, join(
			bytesField(1, []byte("receivables/R1")),
			bytesField(4, []byte(f.supplier.addr)),
			bytesField(5, []byte("utusd")),
			bytesField(6, []byte("95000")),
		)),
		bytesField(12, []byte(f.servicer.addr)),
		bytesField(12, []byte(f.stranger.addr)),
	)
	res, err := f.query.SigningBytes(f.ctx, &types.QuerySigningBytesRequest{Doc: d})
	require.NoError(t, err)
	require.Equal(t, byHand, res.SigningBytes)

	sum := sha256.Sum256(byHand)
	signature, err := f.funder.key.Sign(byHand)
	require.NoError(t, err)
	got, err := f.msg.SubmitIntent(f.ctx, &types.MsgSubmitIntent{
		Submitter: f.stranger.addr, Doc: d, PublicKey: f.funder.key.PubKey().Bytes(), Signature: signature,
	})
	require.NoError(t, err)
	require.Equal(t, hex.EncodeToString(sum[:]), got.IntentId)
	require.Equal(t, got.IntentId, res.Id)

	// Empty fields are left out, except the amount and the embedded deadline.
	empty, err := f.query.SigningBytes(f.ctx, &types.QuerySigningBytesRequest{})
	require.NoError(t, err)
	require.Equal(t, join([]byte("pledge.intents.v1.IntentDoc\x00"), bytesField(8, nil), bytesField(10, []byte("0"))), empty.SigningBytes)
}

func TestSubmitFromTwoClients(t *testing.T) {
	f := newFixture(t)
	d := f.doc(fundType, 95_000)
	id := f.submit(d)
	require.Equal(t, 1, f.count(types.EventOpened))

	again, err := f.msg.SubmitIntent(f.ctx, f.sign(f.funder, f.stranger.addr, d))
	require.NoError(t, err)
	require.Equal(t, &types.MsgSubmitIntentResponse{IntentId: id, Existing: true}, again)
	require.Equal(t, 1, f.count(types.EventOpened))

	i := f.intent(id)
	require.Equal(t, types.IntentState_INTENT_STATE_OPEN, i.State)
	require.Equal(t, int64(95_000), i.Remaining.Int64())
	require.Equal(t, int64(10), i.OpenedHeight)

	// The retry still answers once the type, the intent and the time are over.
	_, err = f.msg.DeprecateType(f.ctx, &types.MsgDeprecateType{Publisher: f.publisher.addr, Name: fundType, Version: 1})
	require.NoError(t, err)
	_, err = f.msg.CancelIntent(f.ctx, &types.MsgCancelIntent{Principal: f.funder.addr, IntentId: id})
	require.NoError(t, err)
	f.ctx = f.ctx.WithBlockHeight(1_000)
	again, err = f.msg.SubmitIntent(f.ctx, f.sign(f.funder, f.funder.addr, d))
	require.NoError(t, err)
	require.True(t, again.Existing)
	require.Equal(t, types.IntentState_INTENT_STATE_CANCELLED, f.intent(id).State)
}

func TestSubmitAuthority(t *testing.T) {
	f := newFixture(t)
	d := f.doc(fundType, 95_000)
	send := func(m *types.MsgSubmitIntent) func() error {
		return func() error { _, err := f.msg.SubmitIntent(f.ctx, m); return err }
	}
	good := f.sign(f.funder, f.servicer.addr, d)

	unsigned := &types.MsgSubmitIntent{Submitter: f.servicer.addr, Doc: d}
	f.refuses(pledgeway.ErrUnauthorized, false, send(unsigned))
	// Someone else's valid signature is not the principal's.
	f.refuses(pledgeway.ErrUnauthorized, false, send(f.sign(f.stranger, f.stranger.addr, d)))
	noKey, noSignature := *good, *good
	noKey.PublicKey, noSignature.Signature = nil, nil
	f.refuses(pledgeway.ErrUnauthorized, false, send(&noKey))
	f.refuses(pledgeway.ErrUnauthorized, false, send(&noSignature))
	// The principal may leave both fields out, but not send a wrong one.
	wrong := *good
	wrong.Submitter, wrong.Signature = f.funder.addr, make([]byte, 64)
	f.refuses(pledgeway.ErrUnauthorized, false, send(&wrong))
	// An altered beneficiary breaks the signature.
	altered := *good
	altered.Doc.Payload = []byte(strings.Replace(string(d.Payload), f.supplier.addr, f.stranger.addr, 1))
	require.NotEqual(t, d.Payload, altered.Doc.Payload)
	f.refuses(pledgeway.ErrUnauthorized, false, send(&altered))
	// A high-s twin of a signature is refused.
	highS := *good
	highS.Signature = append([]byte(nil), good.Signature...)
	order, _ := new(big.Int).SetString("fffffffffffffffffffffffffffffffebaaedce6af48a03bbfd25e8cd0364141", 16)
	order.Sub(order, new(big.Int).SetBytes(good.Signature[32:])).FillBytes(highS.Signature[32:])
	f.refuses(pledgeway.ErrUnauthorized, false, send(&highS))

	direct := &types.MsgSubmitIntent{Submitter: f.funder.addr, Doc: d}
	require.NoError(t, send(direct)())
}

func TestSubmitTerms(t *testing.T) {
	f := newFixture(t)
	tooMuch := types.MaxQuantity.AddRaw(1)
	for name, c := range map[string]struct {
		change func(*types.IntentDoc)
		err    error
	}{
		"chain":              {func(d *types.IntentDoc) { d.ChainId = "columbus-5" }, pledgeway.ErrNotAllowed},
		"unknown type":       {func(d *types.IntentDoc) { d.Type = "receivables/other" }, pledgeway.ErrNotFound},
		"unknown version":    {func(d *types.IntentDoc) { d.TypeVersion = 2 }, pledgeway.ErrNotFound},
		"schema hash":        {func(d *types.IntentDoc) { d.SchemaHash = pledgeway.Hash([]byte("x")) }, pledgeway.ErrConflict},
		"no schema hash":     {func(d *types.IntentDoc) { d.SchemaHash = nil }, pledgeway.ErrConflict},
		"no deadline":        {func(d *types.IntentDoc) { d.Deadline = pledgeway.Deadline{} }, sdkerrors.ErrInvalidRequest},
		"negative deadline":  {func(d *types.IntentDoc) { d.Deadline.UnixTime = -1 }, sdkerrors.ErrInvalidRequest},
		"height at deadline": {func(d *types.IntentDoc) { d.Deadline.Height = 10 }, pledgeway.ErrExpired},
		"time at deadline":   {func(d *types.IntentDoc) { d.Deadline.UnixTime = 1_000 }, pledgeway.ErrExpired},
		"starts too late":    {func(d *types.IntentDoc) { d.Deadline.UnixTime, d.NotBeforeUnixTime = 2_000, 2_000 }, sdkerrors.ErrInvalidRequest},
		"zero quantity":      {func(d *types.IntentDoc) { d.Quantity = sdkmath.ZeroInt() }, sdkerrors.ErrInvalidRequest},
		"negative quantity":  {func(d *types.IntentDoc) { d.Quantity = sdkmath.NewInt(-1) }, sdkerrors.ErrInvalidRequest},
		"unset quantity":     {func(d *types.IntentDoc) { d.Quantity = sdkmath.Int{} }, sdkerrors.ErrInvalidRequest},
		"huge quantity":      {func(d *types.IntentDoc) { d.Quantity = tooMuch }, sdkerrors.ErrInvalidRequest},
		"nonce":              {func(d *types.IntentDoc) { d.Nonce = "a/b" }, sdkerrors.ErrInvalidRequest},
		"denom":              {func(d *types.IntentDoc) { d.Denom = "!" }, sdkerrors.ErrInvalidRequest},
		"payload size":       {func(d *types.IntentDoc) { d.Payload = make([]byte, 4_097) }, pledgeway.ErrLimit},
		"executors":          {func(d *types.IntentDoc) { d.Executors = make([]string, 33) }, pledgeway.ErrLimit},
		"executor":           {func(d *types.IntentDoc) { d.Executors = []string{"x"} }, sdkerrors.ErrInvalidAddress},
		"executor twice":     {func(d *types.IntentDoc) { d.Executors = []string{f.servicer.addr, f.servicer.addr} }, sdkerrors.ErrInvalidRequest},
		"handler refuses":    {func(d *types.IntentDoc) { d.Payload = []byte{0xff} }, sdkerrors.ErrInvalidRequest},
	} {
		t.Run(name, func(t *testing.T) {
			f.t = t
			d := f.doc(fundType, 95_000)
			c.change(&d)
			f.refuses(c.err, false, func() error {
				_, err := f.msg.SubmitIntent(f.ctx, f.sign(f.funder, f.servicer.addr, d))
				return err
			})
		})
	}
}

func TestNonceIsUsedForEver(t *testing.T) {
	f := newFixture(t)
	reuse := func(nonce string) func() error {
		return func() error {
			d := f.doc(fundType, 1_000)
			d.Nonce, d.Deadline = nonce, pledgeway.Deadline{Height: 10_000}
			_, err := f.msg.SubmitIntent(f.ctx, f.sign(f.funder, f.servicer.addr, d))
			return err
		}
	}
	first, second, third := f.doc(fundType, 5), f.doc(fundType, 5), f.doc(fundType, 5)
	cancelled, expired, filled := f.submit(first), f.submit(second), f.submit(third)
	f.refuses(pledgeway.ErrConflict, false, reuse(first.Nonce))

	_, err := f.msg.CancelIntent(f.ctx, &types.MsgCancelIntent{Principal: f.funder.addr, IntentId: cancelled})
	require.NoError(t, err)
	_, err = f.fill(f.servicer, filled, "f", 5)
	require.NoError(t, err)
	f.ctx = f.ctx.WithBlockHeight(100)
	_, err = f.msg.ExpireIntent(f.ctx, &types.MsgExpireIntent{Signer: f.stranger.addr, IntentId: expired})
	require.NoError(t, err)
	for _, n := range []string{first.Nonce, second.Nonce, third.Nonce} {
		f.refuses(pledgeway.ErrConflict, false, reuse(n))
	}

	// The nonce belongs to the principal: another one may use the same word.
	d := f.doc(fundType, 5)
	d.Principal, d.Nonce, d.Deadline.Height = f.stranger.addr, first.Nonce, 200
	_, err = f.msg.SubmitIntent(f.ctx, f.sign(f.stranger, f.servicer.addr, d))
	require.NoError(t, err)
}

func TestTypesAreImmutable(t *testing.T) {
	f := newFixture(t)
	base := types.MsgRegisterType{
		Publisher: f.publisher.addr, Name: fundType, Version: 1, Schema: schemaOf(fundType),
		Handler: expected.HandlerFund, FillRule: types.FillRule_FILL_RULE_EXACT,
	}
	register := func(change func(*types.MsgRegisterType)) func() error {
		return func() error {
			m := base
			change(&m)
			_, err := f.msg.RegisterType(f.ctx, &m)
			return err
		}
	}
	before := f.state()
	require.NoError(t, register(func(*types.MsgRegisterType) {})())
	require.Equal(t, before, f.state())

	f.refuses(pledgeway.ErrConflict, false, register(func(m *types.MsgRegisterType) { m.Schema = "other" }))
	f.refuses(pledgeway.ErrConflict, false, register(func(m *types.MsgRegisterType) { m.Handler = expected.HandlerGuarantee }))
	f.refuses(pledgeway.ErrConflict, false, register(func(m *types.MsgRegisterType) { m.FillRule = types.FillRule_FILL_RULE_PARTIAL }))
	f.refuses(pledgeway.ErrNotAllowed, false, register(func(m *types.MsgRegisterType) { m.Version, m.Handler = 2, "missing" }))
	f.refuses(pledgeway.ErrUnauthorized, false, register(func(m *types.MsgRegisterType) { m.Version, m.Publisher = 2, f.insurer.addr }))
	f.refuses(pledgeway.ErrNotFound, false, register(func(m *types.MsgRegisterType) { m.Name = "nobody/x" }))
	f.refuses(pledgeway.ErrLimit, false, register(func(m *types.MsgRegisterType) { m.Version, m.Schema = 2, strings.Repeat("x", 16_385) }))
	for _, change := range []func(*types.MsgRegisterType){
		func(m *types.MsgRegisterType) { m.Version = 0 },
		func(m *types.MsgRegisterType) { m.Version, m.Schema = 2, "" },
		func(m *types.MsgRegisterType) { m.Version, m.Schema = 2, "\xff" },
		func(m *types.MsgRegisterType) { m.Version, m.FillRule = 2, 0 },
		func(m *types.MsgRegisterType) { m.Version, m.FillRule = 2, 9 },
		func(m *types.MsgRegisterType) { m.Name = "advance" },
	} {
		f.refuses(sdkerrors.ErrInvalidRequest, false, register(change))
	}
	require.NoError(t, register(func(m *types.MsgRegisterType) { m.Version, m.Schema = 2, "other" })())
}

func TestDeprecationStopsOnlyNewIntents(t *testing.T) {
	f := newFixture(t)
	id := f.submit(f.doc(fundType, 7))
	deprecate := func(by account) error {
		_, err := f.msg.DeprecateType(f.ctx, &types.MsgDeprecateType{Publisher: by.addr, Name: fundType, Version: 1})
		return err
	}
	f.refuses(pledgeway.ErrUnauthorized, false, func() error { return deprecate(f.insurer) })
	require.NoError(t, deprecate(f.publisher))
	require.NoError(t, deprecate(f.publisher))
	require.Equal(t, 1, f.count(types.EventTypeDeprecated))
	d := f.doc(fundType, 7)
	f.refuses(pledgeway.ErrNotAllowed, false, func() error {
		_, err := f.msg.SubmitIntent(f.ctx, f.sign(f.funder, f.servicer.addr, d))
		return err
	})
	_, err := f.fill(f.servicer, id, "f", 7)
	require.NoError(t, err)
}
