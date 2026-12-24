package pledgeway_test

import (
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"

	attestation "github.com/terra-money/core/v2/x/attestation/types"
	intents "github.com/terra-money/core/v2/x/intents/types"
	obligations "github.com/terra-money/core/v2/x/obligations/types"
	topics "github.com/terra-money/core/v2/x/topics/types"
)

// eachWay runs a criterion three times: straight through, with every restart
// replaced by an export and import into a fresh application, and with signed
// transactions in real blocks, where a restart opens the database again.
func eachWay(t *testing.T, f func(t *testing.T, r *R1, restart func())) {
	t.Helper()
	t.Run("straight", func(t *testing.T) { f(t, NewR1(New(t)), func() {}) })
	t.Run("reimported", func(t *testing.T) {
		r := NewR1(New(t))
		f(t, r, r.Restart)
	})
	t.Run("live", func(t *testing.T) {
		r := NewR1(NewLive(t))
		f(t, r, r.Restart)
	})
}

// moneyAndRecords are the modules a refused payment must leave alone. x/topics
// is not one of them, because it records the attempt.
var moneyAndRecords = []string{"bank", "policy", "attestation", "intents", "collateral", "obligations"}

func (r *R1) verifyAt(id string, height int64) attestation.Verification {
	r.t.Helper()
	res, err := r.Attestations().VerifyAt(r.Ctx, &attestation.QueryVerifyAtRequest{Id: id, Height: height})
	require.NoError(r.t, err)
	return res.Verification
}

func (r *R1) requireValid(id string, height int64) {
	r.t.Helper()
	require.Equal(r.t, attestation.Verification{Valid: true}, r.verifyAt(id, height))
}

func (r *R1) requireInvalid(id string, height int64, reason string) {
	r.t.Helper()
	require.Equal(r.t, attestation.Verification{Reason: reason}, r.verifyAt(id, height))
}

func (r *R1) attestation(id string) attestation.Attestation {
	r.t.Helper()
	res, err := r.Attestations().Attestation(r.Ctx, &attestation.QueryAttestationRequest{Id: id})
	require.NoError(r.t, err)
	return res.Attestation
}

// about returns every attestation about a subject with a schema.
func (r *R1) about(subject, schema string) []attestation.Attestation {
	r.t.Helper()
	res, err := r.Attestations().AttestationsBySubject(r.Ctx, &attestation.QueryAttestationsBySubjectRequest{Audience: r.NS, Subject: subject})
	require.NoError(r.t, err)
	var out []attestation.Attestation
	for _, a := range res.Attestations {
		if a.Statement.Schema == schema {
			out = append(out, a)
		}
	}
	return out
}

func (r *R1) entries(after uint64, limit uint32) *topics.QueryEntriesResponse {
	r.t.Helper()
	res, err := r.Topics().Entries(r.Ctx, &topics.QueryEntriesRequest{Topic: r.Topic, After: after, Limit: limit})
	require.NoError(r.t, err)
	return res
}

// readAll follows the cursor to the end of the topic.
func (r *R1) readAll(after uint64, limit uint32) (entries []topics.Entry, cursor uint64) {
	r.t.Helper()
	for {
		page := r.entries(after, limit)
		require.False(r.t, page.Gap)
		if len(page.Entries) == 0 {
			require.Equal(r.t, after, page.Cursor)
			return entries, after
		}
		for _, e := range page.Entries {
			after++
			require.Equal(r.t, after, e.Sequence, "a hole or a repeat in the sequence")
		}
		entries = append(entries, page.Entries...)
		require.Equal(r.t, after, page.Cursor)
	}
}

// fill is a direct fill of the funding intent.
func (r *R1) fill(executor, fillID string, quantity int64) *intents.MsgFill {
	return &intents.MsgFill{Executor: r.Actor(executor).String(), IntentId: r.Intent, FillId: fillID, Quantity: amount(quantity)}
}

func (r *R1) revoke(signer, id string) *attestation.MsgRevoke {
	return &attestation.MsgRevoke{Signer: r.Actor(signer).String(), AttestationId: id, Reason: "invoice withdrawn"}
}

func (r *R1) approveMsg(obligation, id string) *obligations.MsgApprove {
	return &obligations.MsgApprove{Signer: r.Actor("stranger").String(), Obligation: obligation, AttestationId: id}
}

// requireNotPaid checks that an execution paid nobody.
func (r *R1) requireNotPaid(cmd topics.Command) {
	r.t.Helper()
	require.NotEqual(r.t, topics.CommandState_COMMAND_STATE_SUCCEEDED, cmd.State)
	require.Empty(r.t, cmd.Effects)
	r.RequireUnpaid()
}

// requireException checks that R1 has one open exception, of a kind.
func (r *R1) requireException(kind, reference string) {
	r.t.Helper()
	all := r.Exceptions()
	require.Len(r.t, all, 1)
	require.Equal(r.t, kind, all[0].Kind)
	require.Equal(r.t, reference, all[0].Reference)
	require.Equal(r.t, obligations.ExceptionState_EXCEPTION_STATE_OPEN, all[0].State)
	require.EqualValues(r.t, 1, r.GetObligation(r.Obligation).OpenExceptions)
}

// highS returns the other valid form of a secp256k1 signature.
func highS(sig []byte) []byte {
	order, _ := new(big.Int).SetString("fffffffffffffffffffffffffffffffebaaedce6af48a03bbfd25e8cd0364141", 16)
	s := new(big.Int).Sub(order, new(big.Int).SetBytes(sig[32:]))
	out := append([]byte{}, sig[:32]...)
	return append(out, s.FillBytes(make([]byte, 32))...)
}

// tryApprove submits a statement and links it. Either step may refuse it.
func (r *R1) tryApprove(obligation string, s attestation.Statement, key Key) error {
	r.t.Helper()
	res, err := Try[attestation.MsgSubmitAttestationResponse](r.Chain, r.Relay("mallory", s, key))
	if err != nil {
		return err
	}
	_, err = r.Tx(r.approveMsg(obligation, res.Id))
	return err
}
