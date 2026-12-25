package keeper_test

import (
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/stretchr/testify/require"

	collateral "github.com/terra-money/core/v2/x/collateral/types"
	intents "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/payments/internal/chaintest"
	"github.com/terra-money/core/v2/x/payments/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	policykeeper "github.com/terra-money/core/v2/x/policy/keeper"
	policy "github.com/terra-money/core/v2/x/policy/types"
)

// PA1: a charge of ten moves ten once and leaves one receipt.
func TestSettleOnce(t *testing.T) {
	f := chaintest.New(t)
	m := f.Authorized(chaintest.Charge("c1"))
	require.Equal(t, types.PaymentStatus_PAYMENT_STATUS_UNSPECIFIED, f.Status("c1"))
	before := f.Sent()
	res, err := f.Settle(m)
	require.NoError(t, err)
	require.False(t, res.Existing)
	require.EqualValues(t, 10, f.Balance(chaintest.Service.Addr))
	require.Equal(t, before+1, f.Sent())

	_, id, err := m.Doc.SigningBytes()
	require.NoError(t, err)
	p := res.Payment
	require.Equal(t, types.Payment{
		Charge: chaintest.Charge("c1"), Payer: chaintest.Payer.Addr, Authorization: id, SettledBy: chaintest.Relay.Addr, SettledUnixTime: 1_000,
		Effect: pledgeway.EffectRef{Module: collateral.ModuleName, Kind: collateral.EffectPayment, Id: chaintest.Budget + "/" + id, Height: 10, TxHash: pledgewayTxHash("tx")},
	}, p)
	got, err := f.Query.Payment(f.Ctx, &types.QueryPaymentRequest{Payee: chaintest.Service.Addr, ChargeId: "c1"})
	require.NoError(t, err)
	require.Equal(t, types.QueryPaymentResponse{Status: types.PaymentStatus_PAYMENT_STATUS_SETTLED, Payment: &p, Refunded: sdkmath.ZeroInt(), Height: 10}, *got)
	settled := 0
	for _, e := range f.Ctx.EventManager().Events() {
		if e.Type == types.EventSettled {
			settled++
		}
	}
	require.Equal(t, 1, settled)
}

// PA1: what the chaintest.Payer signed cannot be bent to another payee, amount,
// resource or chain.
func TestAlteredTermsAreRefused(t *testing.T) {
	f := chaintest.New(t)
	require.NoError(t, f.Reserve(chaintest.Payer, chaintest.Vault, "buyer/stranger", chaintest.Stranger.Addr, 50))
	for name, change := range map[string]func(*types.SettlePayload, *intents.IntentDoc){
		"payee": func(s *types.SettlePayload, _ *intents.IntentDoc) {
			s.Charge.Payee, s.Reservation = chaintest.Stranger.Addr, "buyer/stranger"
		},
		"amount": func(s *types.SettlePayload, d *intents.IntentDoc) {
			s.Charge.Amount, d.Quantity = sdkmath.NewInt(11), sdkmath.NewInt(11)
		},
		"resource": func(s *types.SettlePayload, _ *intents.IntentDoc) {
			s.Charge.ResourceHash = pledgeway.Hash([]byte("GET /all"))
		},
		"charge": func(s *types.SettlePayload, _ *intents.IntentDoc) { s.Charge.Id = "c2" },
		"nonce":  func(_ *types.SettlePayload, d *intents.IntentDoc) { d.Nonce = "other" },
	} {
		t.Run(name, func(t *testing.T) {
			m := f.Authorized(chaintest.Charge("c1"))
			s, err := types.Terms(m.Doc, types.DefaultParams())
			require.NoError(t, err)
			change(&s, &m.Doc)
			m.Doc.Payload, err = s.Marshal()
			require.NoError(t, err)
			f.Refused(pledgeway.ErrUnauthorized, func() error { _, err := f.Settle(m); return err })
		})
	}

	// Even signed, an intent must agree with its charge and its reservation.
	signed := func(change func(*types.SettlePayload), reshape func(*intents.IntentDoc)) func() error {
		return func() error {
			s := chaintest.Payload(chaintest.Charge("c1"))
			if change != nil {
				change(&s)
			}
			d := f.Doc(chaintest.Payer, s)
			if reshape != nil {
				reshape(&d)
			}
			_, err := f.Settle(f.Sign(chaintest.Payer, chaintest.Relay, d))
			return err
		}
	}
	for name, c := range map[string]struct {
		want    error
		change  func(*types.SettlePayload)
		reshape func(*intents.IntentDoc)
	}{
		"quantity":            {sdkerrors.ErrInvalidRequest, nil, func(d *intents.IntentDoc) { d.Quantity = sdkmath.NewInt(9) }},
		"denom":               {sdkerrors.ErrInvalidRequest, nil, func(d *intents.IntentDoc) { d.Denom = "uluna" }},
		"charge chain":        {sdkerrors.ErrInvalidRequest, func(s *types.SettlePayload) { s.Charge.ChainId = "other-1" }, nil},
		"both chains":         {pledgeway.ErrNotAllowed, func(s *types.SettlePayload) { s.Charge.ChainId = "other-1" }, func(d *intents.IntentDoc) { d.ChainId = "other-1" }},
		"scheme":              {pledgeway.ErrNotAllowed, func(s *types.SettlePayload) { s.Charge.Scheme = "upto" }, nil},
		"short hash":          {sdkerrors.ErrInvalidRequest, func(s *types.SettlePayload) { s.Charge.ResourceHash = []byte("x") }, nil},
		"no deadline":         {sdkerrors.ErrInvalidRequest, func(s *types.SettlePayload) { s.Charge.Expires = pledgeway.Deadline{} }, nil},
		"zero":                {sdkerrors.ErrInvalidRequest, func(s *types.SettlePayload) { s.Charge.Amount = sdkmath.ZeroInt() }, nil},
		"expired charge":      {pledgeway.ErrExpired, func(s *types.SettlePayload) { s.Charge.Expires.UnixTime = 1_000 }, nil},
		"expired intent":      {pledgeway.ErrExpired, nil, func(d *intents.IntentDoc) { d.Deadline.UnixTime = 1_000 }},
		"another payee's":     {sdkerrors.ErrInvalidRequest, func(s *types.SettlePayload) { s.Reservation = "buyer/stranger" }, nil},
		"unknown reservation": {pledgeway.ErrNotFound, func(s *types.SettlePayload) { s.Reservation = "buyer/none" }, nil},
		"too much":            {pledgeway.ErrInsufficient, func(s *types.SettlePayload) { s.Charge.Amount = sdkmath.NewInt(101) }, nil},
		"long ID":             {sdkerrors.ErrInvalidRequest, func(s *types.SettlePayload) { s.Charge.Id = pledgeway.HashHex(nil) + "x" }, nil},
		"not a refund":        {pledgeway.ErrNotFound, func(s *types.SettlePayload) { s.Charge.RefundOf = "c9" }, nil},
		"trailing bytes":      {sdkerrors.ErrInvalidRequest, nil, func(d *intents.IntentDoc) { d.Payload = append(d.Payload, 0x78, 0x01) }},
		"other executor":      {pledgeway.ErrUnauthorized, nil, func(d *intents.IntentDoc) { d.Executors = []string{chaintest.Relay2.Addr} }},
	} {
		t.Run("signed "+name, func(t *testing.T) { f.Refused(c.want, signed(c.change, c.reshape)) })
	}
	require.Zero(t, f.Balance(chaintest.Service.Addr))
}

func pledgewayTxHash(tx string) string {
	return pledgeway.NewEffect(sdk.Context{}.WithTxBytes([]byte(tx)), "", "", "").TxHash
}

// PA2: after a lost answer, another facilitator gets the first receipt, also
// with a fresh authorization, and nothing is charged again.
func TestRetriesNeverChargeTwice(t *testing.T) {
	f := chaintest.New(t)
	first := f.Authorized(chaintest.Charge("c1"))
	res, err := f.Settle(first)
	require.NoError(t, err)
	sent := f.Sent()

	again := *first
	again.Submitter = chaintest.Relay2.Addr
	fresh := f.Sign(chaintest.Payer, chaintest.Relay2, f.Doc(chaintest.Payer, chaintest.Payload(chaintest.Charge("c1"))))
	reoffered := chaintest.Charge("c1")
	reoffered.Expires.UnixTime = 9_000
	// All of it still holds when both deadlines have passed.
	for _, now := range []int64{1_010, 5_000} {
		f.Ctx = f.Ctx.WithBlockTime(time.Unix(now, 0)).WithTxBytes([]byte("later"))
		for name, m := range map[string]*types.MsgSettlePayment{
			"same": first, "second facilitator": &again, "fresh authorization": fresh, "offered again": f.Sign(chaintest.Payer, chaintest.Relay2, f.Doc(chaintest.Payer, chaintest.Payload(reoffered))),
		} {
			before := f.Dump()
			got, err := f.Settle(m)
			require.NoError(t, err, name)
			require.True(t, got.Existing, name)
			require.Equal(t, res.Payment, got.Payment, name)
			require.Equal(t, before, f.Dump(), name)
		}
	}
	require.EqualValues(t, 10, f.Balance(chaintest.Service.Addr))
	require.Equal(t, sent, f.Sent())
	f.Ctx = f.Ctx.WithBlockTime(time.Unix(1_000, 0))

	// The charge stays paid for anyone who comes at it another way.
	for name, do := range map[string]func() error{
		"another amount": func() error {
			c := chaintest.Charge("c1")
			c.Amount = sdkmath.NewInt(20)
			_, err := f.Settle(f.Authorized(c))
			return err
		},
		"another payer": func() error {
			_, err := f.Settle(f.Sign(chaintest.Desk, chaintest.Relay, f.Doc(chaintest.Desk, chaintest.Payload(chaintest.Charge("c1")))))
			return err
		},
		"straight to x/intents": func() error {
			m := f.Sign(chaintest.Payer, chaintest.Relay, f.Doc(chaintest.Payer, chaintest.Payload(chaintest.Charge("c1"))))
			_, _, err := f.Intents.Submit(f.Ctx, &intents.MsgSubmitIntent{Submitter: m.Submitter, Doc: m.Doc, PublicKey: m.PublicKey, Signature: m.Signature})
			return err
		},
		// The nonce was used for c1.
		"nonce on another charge": func() error {
			d := f.Doc(chaintest.Payer, chaintest.Payload(chaintest.Charge("c2")))
			d.Nonce = first.Doc.Nonce
			_, err := f.Settle(f.Sign(chaintest.Payer, chaintest.Relay, d))
			return err
		},
	} {
		t.Run(name, func(t *testing.T) { f.Refused(pledgeway.ErrConflict, do) })
	}
}

// Two authorizations of one charge can be open at once. One pays.
func TestOpenAuthorizationsRace(t *testing.T) {
	f := chaintest.New(t)
	var ids []string
	for range 2 {
		m := f.Authorized(chaintest.Charge("c1"))
		id, _, err := f.Intents.Submit(f.Ctx, &intents.MsgSubmitIntent{Submitter: m.Submitter, Doc: m.Doc, PublicKey: m.PublicKey, Signature: m.Signature})
		require.NoError(t, err)
		ids = append(ids, id)
	}
	require.Equal(t, types.PaymentStatus_PAYMENT_STATUS_PENDING, f.Status("c1"))
	f.Refused(pledgeway.ErrState, func() error {
		_, err := f.Vaults.Release(f.Ctx, &collateral.MsgRelease{Owner: chaintest.Payer.Addr, Reservation: chaintest.Budget})
		return err
	})

	fill := func(id string) error {
		_, _, err := f.Intents.Fill(f.Ctx, chaintest.Relay.Addr, intents.FillCommand{IntentId: id, FillId: "f", Quantity: sdkmath.NewInt(10)})
		return err
	}
	require.NoError(t, fill(ids[1]))
	f.Refused(pledgeway.ErrConflict, func() error {
		err := fill(ids[0])
		require.True(t, pledgeway.IsTerminal(err))
		return err
	})
	require.EqualValues(t, 10, f.Balance(chaintest.Service.Addr))
	got, err := f.Query.PaymentByAuthorization(f.Ctx, &types.QueryPaymentByAuthorizationRequest{Authorization: ids[1]})
	require.NoError(t, err)
	require.Equal(t, "c1", got.Payment.Charge.Id)

	_, err = f.Intents.Cancel(f.Ctx, chaintest.Payer.Addr, ids[0])
	require.NoError(t, err)
	freed, err := f.Vaults.Release(f.Ctx, &collateral.MsgRelease{Owner: chaintest.Payer.Addr, Reservation: chaintest.Budget})
	require.NoError(t, err)
	require.EqualValues(t, 90, freed.Int64())
}

// An intent accepted some other way, as x/agents does for a delegate, needs no
// second signature.
func TestSettleAcceptedIntent(t *testing.T) {
	f := chaintest.New(t)
	m := f.Authorized(chaintest.Charge("c1"))
	_, _, err := f.Intents.Submit(f.Ctx, &intents.MsgSubmitIntent{Submitter: m.Submitter, Doc: m.Doc, PublicKey: m.PublicKey, Signature: m.Signature})
	require.NoError(t, err)
	_, err = f.Settle(&types.MsgSettlePayment{Submitter: chaintest.Relay2.Addr, Doc: m.Doc})
	require.NoError(t, err)
	// Without one, a signature is needed.
	f.Refused(pledgeway.ErrUnauthorized, func() error {
		_, err := f.Settle(&types.MsgSettlePayment{Submitter: chaintest.Relay2.Addr, Doc: f.Doc(chaintest.Payer, chaintest.Payload(chaintest.Charge("c2")))})
		return err
	})
	// The chaintest.Payer's own transaction is one.
	_, err = f.Settle(&types.MsgSettlePayment{Submitter: chaintest.Payer.Addr, Doc: f.Doc(chaintest.Payer, chaintest.Payload(chaintest.Charge("c2")))})
	require.NoError(t, err)
}

// Freezing the recipient after the preflight leaves neither a transfer nor a
// receipt, and so does every other failure.
func TestFailedDebitsLeaveNoReceipt(t *testing.T) {
	f := chaintest.New(t)
	m := f.Authorized(chaintest.Charge("c1"))
	verify := func() *types.QueryVerifyPaymentResponse {
		before := f.Dump()
		res, err := f.Query.VerifyPayment(f.Ctx, &types.QueryVerifyPaymentRequest{Settlement: *m})
		require.NoError(t, err)
		require.Equal(t, before, f.Dump(), "a preflight wrote something")
		return res
	}
	require.Equal(t, types.QueryVerifyPaymentResponse{Valid: true}, *verify())

	rules := policykeeper.NewMsgServerImpl(f.Policy)
	_, err := rules.SetRules(f.Ctx, &policy.MsgSetRules{Signer: chaintest.Payer.Addr, Rules: policy.Rules{
		Scope: chaintest.Vault, Admin: chaintest.Payer.Addr, Guardian: chaintest.Guardian.Addr, Recovery: []string{chaintest.Recovery.Addr}, RecoveryThreshold: 1, RelaxationDelayBlocks: 5,
	}})
	require.NoError(t, err)
	calm := f.Ctx
	attempt := func() error { _, err := f.Settle(m); return err }

	f.Ctx, _ = calm.CacheContext()
	_, err = rules.BlockWallet(f.Ctx, &policy.MsgBlockWallet{Signer: chaintest.Guardian.Addr, Scope: chaintest.Vault, Address: chaintest.Service.Addr, Direction: policy.Direction_DIRECTION_DESTINATION, Reason: "fraud", ReviewUnixTime: 9_000})
	require.NoError(t, err)
	f.Refused(pledgeway.ErrDenied, attempt)
	require.Equal(t, types.PaymentStatus_PAYMENT_STATUS_UNSPECIFIED, f.Status("c1"))
	res := verify()
	require.False(t, res.Valid)
	require.Equal(t, "pledgeway", res.Codespace)
	require.Equal(t, pledgeway.ErrDenied.ABCICode(), res.Code)

	f.Ctx, _ = calm.CacheContext()
	_, err = rules.Pause(f.Ctx, &policy.MsgPause{Signer: chaintest.Guardian.Addr, Scope: chaintest.Vault, Action: expected.ActionConsume, Reason: "incident"})
	require.NoError(t, err)
	f.Refused(pledgeway.ErrHeld, attempt)

	f.Ctx, _ = calm.CacheContext()
	f.Bank.Fail = chaintest.ErrBank
	f.Refused(chaintest.ErrBank, attempt)
	f.Bank.Fail, f.Bank.Blocked = nil, chaintest.Service.Addr
	f.Refused(sdkerrors.ErrUnauthorized, attempt)
	f.Bank.Blocked = ""
	require.NoError(t, attempt())
	require.EqualValues(t, 10, f.Balance(chaintest.Service.Addr))
}

// A payment's send hook finds the charge paid already.
func TestSendHookCannotPayAgain(t *testing.T) {
	f := chaintest.New(t)
	fresh := f.Authorized(chaintest.Charge("c1"))
	calls := 0
	f.Bank.Hook = func(ctx sdk.Context) {
		calls++
		res, err := f.Msg.SettlePayment(ctx, fresh)
		require.NoError(t, err)
		require.True(t, res.Existing)
	}
	_, err := f.Settle(f.Authorized(chaintest.Charge("c1")))
	require.NoError(t, err)
	require.Equal(t, 1, calls)
	require.EqualValues(t, 10, f.Balance(chaintest.Service.Addr))
}

// Only those who can pay from a chaintest.Vault can tie up its reservations.
func TestStrangerCannotUseTheVault(t *testing.T) {
	f := chaintest.New(t)
	f.Refused(pledgeway.ErrUnauthorized, func() error {
		_, err := f.Settle(f.Sign(chaintest.Stranger, chaintest.Relay, f.Doc(chaintest.Stranger, chaintest.Payload(chaintest.Charge("c1")))))
		return err
	})
	_, err := policykeeper.NewMsgServerImpl(f.Policy).SetRules(f.Ctx, &policy.MsgSetRules{Signer: chaintest.Payer.Addr, Rules: policy.Rules{
		Scope: chaintest.Vault, Admin: chaintest.Payer.Addr, Recovery: []string{chaintest.Recovery.Addr}, RecoveryThreshold: 1, RelaxationDelayBlocks: 5,
		Grants: []policy.Grant{{Principal: chaintest.Stranger.Addr, Actions: []string{expected.ActionConsume}, Denom: chaintest.USD, MaxAmount: sdkmath.NewInt(10)}},
	}})
	require.NoError(t, err)
	res, err := f.Settle(f.Sign(chaintest.Stranger, chaintest.Relay, f.Doc(chaintest.Stranger, chaintest.Payload(chaintest.Charge("c1")))))
	require.NoError(t, err)
	require.Equal(t, chaintest.Stranger.Addr, res.Payment.Payer)
}

// With an offer key, nobody can occupy a charge ID with made-up terms.
func TestOfferKey(t *testing.T) {
	f := chaintest.New(t)
	key := chaintest.NewAccount("offer key")
	set := func(k []byte) error {
		_, err := f.Msg.SetOfferKey(f.Ctx, &types.MsgSetOfferKey{Payee: chaintest.Service.Addr, PublicKey: k})
		return err
	}
	f.Refused(sdkerrors.ErrInvalidRequest, func() error { return set([]byte("short")) })
	require.NoError(t, set(key.Key.PubKey().Bytes()))
	pay := func(by chaintest.Account, signed, sent types.Charge) error {
		b, err := signed.SigningBytes()
		require.NoError(t, err)
		s := chaintest.Payload(sent)
		s.OfferSignature, err = by.Key.Sign(b)
		require.NoError(t, err)
		_, err = f.Settle(f.Sign(chaintest.Payer, chaintest.Relay, f.Doc(chaintest.Payer, s)))
		return err
	}
	cheap := chaintest.Charge("c1")
	cheap.Amount = sdkmath.OneInt()
	f.Refused(pledgeway.ErrUnauthorized, func() error { _, err := f.Settle(f.Authorized(cheap)); return err })
	f.Refused(pledgeway.ErrUnauthorized, func() error { return pay(key, chaintest.Charge("c1"), cheap) })
	f.Refused(pledgeway.ErrUnauthorized, func() error { return pay(chaintest.Service, chaintest.Charge("c1"), chaintest.Charge("c1")) })
	require.NoError(t, pay(key, chaintest.Charge("c1"), chaintest.Charge("c1")))
	require.NoError(t, set(nil))
	_, err := f.Settle(f.Authorized(chaintest.Charge("c2")))
	require.NoError(t, err)
}

// A refund is a payment of its own that points at the original.
func TestRefund(t *testing.T) {
	f := chaintest.New(t)
	_, err := f.Settle(f.Authorized(chaintest.Charge("c1")))
	require.NoError(t, err)
	f.Fund(chaintest.Service, "seller/main", "seller/refunds", chaintest.Payer.Addr, 50, 50)
	refund := func(id, of string, amount int64) *types.MsgSettlePayment {
		c := chaintest.Charge(id)
		c.Payee, c.RefundOf, c.Amount = chaintest.Payer.Addr, of, sdkmath.NewInt(amount)
		return f.Sign(chaintest.Service, chaintest.Relay, f.Doc(chaintest.Service, types.SettlePayload{Charge: c, Vault: "seller/main", Reservation: "seller/refunds"}))
	}
	try := func(m *types.MsgSettlePayment) func() error {
		return func() error { _, err := f.Settle(m); return err }
	}
	f.Refused(sdkerrors.ErrInvalidRequest, try(refund("r0", "c1", 11)))
	require.NoError(t, try(refund("r1", "c1", 6))())
	require.NoError(t, try(refund("r1", "c1", 6))())
	f.Refused(sdkerrors.ErrInvalidRequest, try(refund("r2", "c1", 5)))
	require.NoError(t, try(refund("r2", "c1", 4))())
	f.Refused(nil, try(refund("r3", "c1", 1)))
	require.EqualValues(t, 10, f.Balance(chaintest.Payer.Addr))
	res, err := f.Query.Payment(f.Ctx, &types.QueryPaymentRequest{Payee: chaintest.Service.Addr, ChargeId: "c1"})
	require.NoError(t, err)
	require.EqualValues(t, 10, res.Refunded.Int64())
	restart(f)
}

func TestParamsAndQueries(t *testing.T) {
	f := chaintest.New(t)
	f.Refused(pledgeway.ErrUnauthorized, func() error {
		_, err := f.Msg.UpdateParams(f.Ctx, &types.MsgUpdateParams{Authority: chaintest.Stranger.Addr, Params: types.DefaultParams()})
		return err
	})
	f.Refused(sdkerrors.ErrInvalidRequest, func() error {
		_, err := f.Msg.UpdateParams(f.Ctx, &types.MsgUpdateParams{Authority: chaintest.Gov})
		return err
	})
	_, err := f.Msg.UpdateParams(f.Ctx, &types.MsgUpdateParams{Authority: chaintest.Gov, Params: types.Params{MaxIdLength: 2, MaxPageSize: 2}})
	require.NoError(t, err)
	for _, id := range []string{"c1", "c2", "c3"} {
		_, err := f.Settle(f.Authorized(chaintest.Charge(id)))
		require.NoError(t, err)
	}
	f.Refused(sdkerrors.ErrInvalidRequest, func() error { _, err := f.Settle(f.Authorized(chaintest.Charge("c10"))); return err })
	page, err := f.Query.Payments(f.Ctx, &types.QueryPaymentsRequest{Payee: chaintest.Service.Addr})
	require.NoError(t, err)
	require.Len(t, page.Payments, 2)
	require.NotEmpty(t, page.Pagination.NextKey)
	c := chaintest.Charge("c1")
	b, err := f.Query.SigningBytes(f.Ctx, &types.QuerySigningBytesRequest{Charge: c})
	require.NoError(t, err)
	want, err := c.SigningBytes()
	require.NoError(t, err)
	require.Equal(t, want, b.SigningBytes)
	_, err = f.Query.OfferKey(f.Ctx, &types.QueryOfferKeyRequest{Payee: chaintest.Service.Addr})
	require.Error(t, err)
	_, err = f.Query.PaymentByAuthorization(f.Ctx, &types.QueryPaymentByAuthorizationRequest{Authorization: "x"})
	require.Error(t, err)
}
