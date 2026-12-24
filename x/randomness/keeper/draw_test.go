package keeper_test

import (
	"testing"

	"cosmossdk.io/collections"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/pledgeway/expected"
	pricetypes "github.com/terra-money/core/v2/x/priceoracle/types"
	"github.com/terra-money/core/v2/x/randomness/beacon"
	"github.com/terra-money/core/v2/x/randomness/types"
	topicstypes "github.com/terra-money/core/v2/x/topics/types"
)

const (
	pending     = types.RoundStatus_ROUND_STATUS_PENDING
	ready       = types.RoundStatus_ROUND_STATUS_READY
	unavailable = types.RoundStatus_ROUND_STATUS_UNAVAILABLE
	month       = "2026-12"
)

// four starts four equal validators with a key that needs three of them. Epoch
// 1 starts at height 2 with a cutoff every 3 blocks: 5, 8, 11 and so on.
func four(t testing.TB) (*network, types.Epoch) {
	validators := newValidators(10, 10, 10, 10)
	e := give(t, "first", types.Epoch{Number: 1, ActivationHeight: 2, RoundInterval: 3}, 3, validators, map[*validator][]beacon.KeyFile{})
	g := *types.DefaultGenesis()
	g.Epochs = []types.Epoch{e}
	return newNetwork(t, validators, g, 1), e
}

// RN1: a hundred funded obligations are committed, the draw binds before any
// share can exist, three of four holders finish it, and anyone gets the same
// five from the proof.
func TestAuditDraw(t *testing.T) {
	n, e := four(t)
	n.validators[3].mute = true
	n.until(2)
	n.ok(audit(month, batch(100)))
	d := n.draw(auditID(month))
	require.Equal(t, pending, d.Status)
	require.EqualValues(t, 3, d.Draw.Height)
	require.EqualValues(t, 5, d.Draw.Request.CutoffHeight)
	require.Equal(t, []any{uint64(1), uint64(1), e.KeyId}, []any{d.Draw.Request.Epoch, d.Draw.Request.Round, d.Draw.Request.KeyId})
	require.Len(t, d.Population.Members, 100)
	require.EqualValues(t, 3, d.Population.EligibilityHeight)
	require.Empty(t, d.Seed)

	// Height 5 is the cutoff. Its block is final when 6 is voted on, and the
	// shares of 6 are in block 7.
	n.until(6)
	require.Empty(t, n.round(1, 1).Received)
	require.Equal(t, pending, n.draw(auditID(month)).Status)
	n.next()
	r := n.round(1, 1)
	require.Equal(t, ready, r.Round.Status)
	require.EqualValues(t, 7, r.Round.ResolvedHeight)
	require.Equal(t, []uint32{0, 1, 2}, r.Round.Contributors)
	require.True(t, r.Simulated)

	p := n.proof(auditID(month), e.Key.Public())
	require.Len(t, p.Sample, 5)
	seen := map[string]bool{}
	for _, id := range p.Sample {
		require.Contains(t, batch(100), id)
		require.False(t, seen[id])
		seen[id] = true
	}

	// Every node restarts over its database and gives the same proof.
	for _, v := range n.validators {
		require.NoError(t, v.app.Close())
		n.start(v)
	}
	n.next()
	n.next()
	require.Equal(t, p, n.proof(auditID(month), e.Key.Public()))
	require.Equal(t, r, n.round(1, 1))
}

// Independent chains with other holders, other orders of the votes and other
// heights of the shares reach the same bytes.
func TestAnySubsetInAnyOrder(t *testing.T) {
	var want types.DrawProof
	for i, powers := range [][]int64{{10, 10, 10, 10}, {10, 11, 12, 13}, {13, 12, 11, 10}, {10, 13, 10, 13}, {10, 10, 10, 10}} {
		validators := newValidators(powers...)
		e := give(t, "first", types.Epoch{Number: 1, ActivationHeight: 2, RoundInterval: 3}, 3, validators, map[*validator][]beacon.KeyFile{})
		g := *types.DefaultGenesis()
		g.Epochs = []types.Epoch{e}
		n := newNetwork(t, validators, g, 1)
		if i < 4 {
			validators[i].mute = true
		} else {
			// One share arrives in each block, the highest index first.
			for j, v := range validators {
				v.forge = func(height int64, honest []byte) []byte {
					if height < int64(10-j) {
						return replaceShares(t, honest, nil)
					}
					return honest
				}
			}
		}
		n.until(2)
		n.ok(audit(month, batch(100)))
		n.until(12)
		p := n.proof(auditID(month), e.Key.Public())
		if i == 0 {
			want = p
		}
		require.Equal(t, want, p)
	}
}

// RN2: with two shares the chain and the prices go on and the draw waits. The
// third arrives much later and finishes the original round. The queued
// delivery then succeeds, and repeating it changes nothing.
func TestStallAndDelivery(t *testing.T) {
	n, e := four(t)
	n.validators[2].mute, n.validators[3].mute = true, true
	n.until(2)
	n.ok(audit(month, batch(100)))
	bound := n.draw(auditID(month)).Draw
	body, err := (&types.DeliverDraw{Draw: auditID(month)}).Marshal()
	require.NoError(t, err)
	enqueue := func(id string) *topicstypes.MsgEnqueue {
		return &topicstypes.MsgEnqueue{Publisher: owner, Topic: "demo/draws", CommandId: id, Handler: expected.HandlerDrawResult, HandlerVersion: 1, Body: body}
	}
	execute := func(id string) topicstypes.Command {
		n.ok(&topicstypes.MsgExecute{Executor: owner, Topic: "demo/draws", CommandId: id})
		v := n.validators[0]
		c, err := v.app.topics.Commands.Get(v.committed(t), collections.Join("demo/draws", id))
		require.NoError(t, err)
		return c
	}
	n.ok(enqueue("c1"))
	for range 10 {
		c := execute("c1")
		require.Equal(t, topicstypes.CommandState_COMMAND_STATE_PENDING, c.State)
		require.Equal(t, pricetypes.PriceState_PRICE_STATE_FRESH, n.price())
	}
	require.Equal(t, []uint32{0, 1}, n.round(1, 1).Received)

	// Restart in the middle of the stall. The stored shares stay.
	for _, v := range n.validators {
		require.NoError(t, v.app.Close())
		n.start(v)
	}
	n.next()
	n.next()
	require.Equal(t, []uint32{0, 1}, n.round(1, 1).Received)
	require.Equal(t, bound, n.draw(auditID(month)).Draw)

	n.validators[3].mute = false
	n.next()
	n.next()
	r := n.round(1, 1)
	require.Equal(t, ready, r.Round.Status)
	require.Equal(t, []uint32{0, 1, 3}, r.Round.Contributors)
	p := n.proof(auditID(month), e.Key.Public())
	require.Equal(t, bound.Request, p.Request)

	done := execute("c1")
	require.Equal(t, topicstypes.CommandState_COMMAND_STATE_SUCCEEDED, done.State)
	require.Len(t, done.Effects, 2)
	require.Equal(t, done, execute("c1"))
	n.ok(enqueue("c2"))
	require.Equal(t, done.Effects, execute("c2").Effects)
	require.Equal(t, p, n.proof(auditID(month), e.Key.Public()))

	// The other holder's late share changes nothing either.
	n.validators[2].mute = false
	n.next()
	n.next()
	require.Equal(t, r, n.round(1, 1))
}

// RN3, without the shared network: of seven validators three keep their shares
// back and all vote. The key rotates meanwhile. The fifth share finishes the
// round under the key it was bound to.
func TestSevenWithRotation(t *testing.T) {
	validators := newValidators(10, 10, 10, 10, 10, 10, 10)
	files := map[*validator][]beacon.KeyFile{}
	first := give(t, "seven", types.Epoch{Number: 1, ActivationHeight: 2, RoundInterval: 3}, 5, validators, files)
	second := give(t, "eight", types.Epoch{Number: 2, ActivationHeight: 14, RoundInterval: 2}, 5, validators, files)
	g := *types.DefaultGenesis()
	g.Epochs = []types.Epoch{first}
	n := newNetwork(t, validators, g, 1)
	for _, v := range validators[4:] {
		v.mute = true
	}
	n.until(2)
	n.ok(audit(month, batch(100)), &types.MsgRegisterEpoch{Authority: authority, Epoch: second})
	n.until(14)
	require.Equal(t, []uint32{0, 1, 2, 3}, n.round(1, 1).Received)
	require.Equal(t, pricetypes.PriceState_PRICE_STATE_FRESH, n.price())
	n.ok(&types.MsgRequestRandomness{Requester: owner, Draw: "demo/later", InputCommitment: second.KeyId})
	require.EqualValues(t, 2, n.draw("demo/later").Draw.Request.Epoch)
	n.until(20)
	require.Equal(t, []uint32{0, 1, 2, 3}, n.round(2, 1).Received)

	validators[6].mute = false
	n.next()
	n.next()
	old, latest := n.proof(auditID(month), first.Key.Public()), n.proof("demo/later", second.Key.Public())
	require.Equal(t, first.KeyId, old.Request.KeyId)
	require.NotEqual(t, old.Output, latest.Output)
	_, err := old.Verify(second.Key.Public())
	require.Error(t, err)

	// A chain that starts from the export has the same proofs.
	exported := n.export()
	m := newNetwork(t, newValidators(10, 10, 10, 10, 10, 10, 10), exported, n.height+1)
	m.next()
	require.Equal(t, old, m.proof(auditID(month), first.Key.Public()))
	require.Equal(t, latest, m.proof("demo/later", second.Key.Public()))
	require.Equal(t, exported, m.export())
}

// Whatever happens after the commitment, the request, the population and the
// sample stay, and the period cannot be drawn again.
func TestNoSecondDraw(t *testing.T) {
	n, e := four(t)
	n.until(2)
	original := audit(month, batch(100))
	n.ok(original)
	bound := n.draw(auditID(month))
	refused := func() {
		t.Helper()
		fewer, bigger := audit(month, batch(99)), audit(month, batch(100))
		bigger.SampleSize = 6
		n.next(fewer, bigger, original,
			audit("2027-01", batch(100)),
			&types.MsgRequestRandomness{Requester: owner, Draw: auditID("2026-10"), InputCommitment: make([]byte, 32)},
		)
		require.Contains(t, n.results[0].Log, "different content")
		require.Contains(t, n.results[1].Log, "different content")
		require.Zero(t, n.results[2].Code, "the same request again gets the first answer")
		require.Contains(t, n.results[3].Log, "has not ended")
		require.Contains(t, n.results[4].Log, "only CommitAudit")
	}
	refused()
	require.Equal(t, bound, n.draw(auditID(month)))
	n.until(7)
	p := n.proof(auditID(month), e.Key.Public())
	refused()
	n.until(12)
	require.Equal(t, p, n.proof(auditID(month), e.Key.Public()))
	require.Equal(t, bound.Draw, n.draw(auditID(month)).Draw)
}

func TestUnavailable(t *testing.T) {
	n, e := four(t)
	for _, v := range n.validators[1:] {
		v.mute = true
	}
	n.until(2)
	n.ok(audit(month, batch(100)), &types.MsgUpdateParams{Authority: authority, Params: types.Params{
		MaxPendingRounds: 1, MinStallBlocks: 3, MaxPopulation: 100, MaxIdLength: 128, MaxPageSize: 10,
	}})
	give := func(signer string) *types.MsgMarkUnavailable {
		return &types.MsgMarkUnavailable{Authority: signer, Epoch: 1, Round: 1, Reason: "three holders lost their keys"}
	}
	other := &types.MsgRequestRandomness{Requester: owner, Draw: "demo/lottery", InputCommitment: e.KeyId}
	n.until(6)
	n.next(give(authority), give(owner), other)
	require.Contains(t, n.results[0].Log, "from height 8")
	require.Contains(t, n.results[1].Log, "not authorized")
	require.Contains(t, n.results[2].Log, "waiting for shares already")
	n.ok(give(authority), give(authority), other)
	d := n.draw(auditID(month))
	require.Equal(t, unavailable, d.Status)
	require.Equal(t, "three holders lost their keys", d.Reason)
	require.Empty(t, d.Sample)

	// The holders come back. The round stays closed and the next one works.
	for _, v := range n.validators {
		v.mute = false
	}
	body, err := (&types.DeliverDraw{Draw: auditID(month)}).Marshal()
	require.NoError(t, err)
	n.ok(&topicstypes.MsgEnqueue{Publisher: owner, Topic: "demo/draws", CommandId: "c", Handler: expected.HandlerDrawResult, HandlerVersion: 1, Body: body},
		&topicstypes.MsgExecute{Executor: owner, Topic: "demo/draws", CommandId: "c"})
	v := n.validators[0]
	c, err := v.app.topics.Commands.Get(v.committed(t), collections.Join("demo/draws", "c"))
	require.NoError(t, err)
	require.Equal(t, topicstypes.CommandState_COMMAND_STATE_REJECTED, c.State)
	n.until(16)
	require.Equal(t, d, n.draw(auditID(month)))
	require.Empty(t, n.round(1, 1).Received)
	require.NotEmpty(t, n.proof("demo/lottery", e.Key.Public()).Seed)
	n.next(audit(month, batch(100)), audit(month, batch(98)))
	require.Zero(t, n.results[0].Code)
	require.NotZero(t, n.results[1].Code)
	require.Equal(t, unavailable, n.draw(auditID(month)).Status)
}
