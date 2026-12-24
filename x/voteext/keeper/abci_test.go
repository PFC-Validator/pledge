package keeper_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand"
	"slices"
	"testing"

	abci "github.com/cometbft/cometbft/abci/types"
	cmttypes "github.com/cometbft/cometbft/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	pricetypes "github.com/terra-money/core/v2/x/priceoracle/types"
	"github.com/terra-money/core/v2/x/voteext/types"
	"github.com/terra-money/core/v2/x/voteext/voteexttest"
)

// probe is a slot that carries fixed bytes and counts, in an event, what it
// receives.
type probe struct {
	data   []byte
	extend func() ([]byte, error)
	apply  func(types.Votes) error
}

func (*probe) Info() types.SlotInfo {
	return types.SlotInfo{Slot: 7, Name: "probe", Version: 1, MaxBytes: 256}
}

func (p *probe) Extend(sdk.Context) ([]byte, error) {
	if p.extend != nil {
		return p.extend()
	}
	return p.data, nil
}

func (p *probe) Apply(ctx sdk.Context, votes types.Votes) error {
	for _, v := range votes.Votes {
		ctx.EventManager().EmitEvent(sdk.NewEvent("probe",
			sdk.NewAttribute("height", fmt.Sprint(votes.Height)), sdk.NewAttribute("data", string(v.Data))))
	}
	if p.apply != nil {
		return p.apply(votes)
	}
	return nil
}

func network(t *testing.T, enable int64, probes ...*probe) *voteexttest.Network {
	return voteexttest.NewNetwork(t, voteexttest.Config{
		Powers: []int64{10, 10, 10, 10}, EnableHeight: enable,
		Slots: func(i int) []types.Slot { return []types.Slot{probes[i%len(probes)]} },
	})
}

func probed(res *abci.ResponseFinalizeBlock) (data []string) {
	for _, e := range res.Events {
		if e.Type == "probe" {
			data = append(data, e.Attributes[0].Value+":"+e.Attributes[1].Value)
		}
	}
	return data
}

func paramsTx(t *testing.T, n *voteexttest.Network, blocks uint64) []byte {
	return n.Validators[0].App.Tx(t, &pricetypes.MsgUpdateParams{
		Authority: voteexttest.Authority, Params: pricetypes.Params{HistoryBlocks: blocks, MaxPageSize: 10},
	})
}

func TestActivation(t *testing.T) {
	const enable = 4
	n := network(t, enable, &probe{data: []byte("x")})
	for height := int64(1); height <= enable+2; height++ {
		tx := paramsTx(t, n, uint64(100+height))
		res := n.Next(tx)
		block := n.Blocks[len(n.Blocks)-1]
		if height <= enable {
			// Nothing differs from a chain without the module: not the block,
			// not the events and not the state.
			require.Equal(t, [][]byte{tx}, block.Txs)
			require.Empty(t, probed(res))
			require.Equal(t, types.Status{}, n.Tally())
		} else {
			require.Len(t, block.Txs, 2)
			require.True(t, types.IsCommitted(block.Txs[0]))
			require.Equal(t, tx, block.Txs[1])
			require.NotZero(t, res.TxResults[0].Code, "the injected bytes are not a transaction")
			want := fmt.Sprintf("%d:x", height-1)
			require.Equal(t, []string{want, want, want, want}, probed(res))
			last := n.Tally().Last
			require.Equal(t, height-1, last.SignedHeight)
			require.Equal(t, height, last.AppliedHeight)
			require.Equal(t, []int64{40, 40}, []int64{last.TotalPower, last.SignedPower})
		}
		last := res.TxResults[len(res.TxResults)-1]
		require.Zero(t, last.Code, last.Log)
		params, err := n.Validators[1].App.Prices.Params.Get(n.Validators[1].App.Committed(t))
		require.NoError(t, err)
		require.Equal(t, uint64(100+height), params.HistoryBlocks)
	}
	require.Zero(t, n.Refused)
	n.Replay()
}

func TestNeverEnabled(t *testing.T) {
	n := network(t, 0, &probe{data: []byte("x")})
	for range 3 {
		n.Next()
	}
	require.Equal(t, types.Status{}, n.Tally())
}

func TestEveryoneSilent(t *testing.T) {
	n := network(t, 1, &probe{})
	for range 4 {
		n.Next()
	}
	require.EqualValues(t, 4, n.Tally().Last.Empty)
	require.Zero(t, n.Tally().AbsentBlocks)
}

// A proposer that changes anything the others signed gets its block refused,
// and the next proposer's block goes through.
func TestForgedCommit(t *testing.T) {
	decode := func(t *testing.T, tx []byte) types.CommittedExtensions {
		c, err := types.DecodeCommitted(tx, 4)
		require.NoError(t, err)
		return c
	}
	encode := func(t *testing.T, c types.CommittedExtensions) []byte {
		tx, err := types.EncodeCommitted(c)
		require.NoError(t, err)
		return tx
	}
	for name, forge := range map[string]func(t *testing.T, tx, previous []byte) []byte{
		"changed data": func(t *testing.T, tx, _ []byte) []byte {
			c := decode(t, tx)
			for i, v := range c.Votes {
				c.Votes[i].Extension = bytes.ReplaceAll(v.Extension, []byte("honest"), []byte("forged"))
			}
			return encode(t, c)
		},
		"another validator's extension": func(t *testing.T, tx, _ []byte) []byte {
			c := decode(t, tx)
			c.Votes[0], c.Votes[1] = c.Votes[1], c.Votes[0]
			return encode(t, c)
		},
		"last block's extensions": func(_ *testing.T, _, previous []byte) []byte { return previous },
		"last block's extensions under a new height": func(t *testing.T, tx, previous []byte) []byte {
			c := decode(t, previous)
			c.Height = decode(t, tx).Height
			return encode(t, c)
		},
		"extension of an absent validator": func(t *testing.T, tx, _ []byte) []byte {
			c := decode(t, tx)
			for i, v := range c.Votes {
				if len(v.Signature) == 0 {
					c.Votes[i] = c.Votes[(i+1)%4]
				}
			}
			return encode(t, c)
		},
		"extension without a signature": func(t *testing.T, tx, _ []byte) []byte {
			c := decode(t, tx)
			for i := range c.Votes {
				c.Votes[i].Signature = nil
			}
			return encode(t, c)
		},
		"one vote more": func(t *testing.T, tx, _ []byte) []byte {
			c := decode(t, tx)
			c.Votes = append(c.Votes, c.Votes[0])
			return encode(t, c)
		},
		"one vote less": func(t *testing.T, tx, _ []byte) []byte {
			c := decode(t, tx)
			c.Votes = c.Votes[:3]
			return encode(t, c)
		},
		"another version": func(t *testing.T, tx, _ []byte) []byte {
			c := decode(t, tx)
			c.Version++
			return encode(t, c)
		},
		"unknown field": func(_ *testing.T, tx, _ []byte) []byte { return append(bytes.Clone(tx), 0x78, 1) },
		"cut off":       func(_ *testing.T, tx, _ []byte) []byte { return tx[:len(tx)-5] },
		"prefix only":   func(_ *testing.T, tx, _ []byte) []byte { return tx[:16] },
		"oversized": func(t *testing.T, tx, _ []byte) []byte {
			c := decode(t, tx)
			c.Votes[0].Extension = make([]byte, types.MaxCommittedBytes(4))
			return encode(t, c)
		},
	} {
		t.Run(name, func(t *testing.T) {
			n := network(t, 1, &probe{data: []byte("honest")})
			n.Validators[3].Absent = true
			for range 4 {
				n.Next()
			}
			previous := n.Blocks[3].Txs[0]
			liar := n.Validators[(n.Height+1)%4]
			require.False(t, liar.Absent)
			n.Tamper = func(proposer *voteexttest.Validator, txs [][]byte) [][]byte {
				if proposer != liar {
					return txs
				}
				return append([][]byte{forge(t, txs[0], previous)}, txs[1:]...)
			}
			res := n.Next()
			require.Equal(t, 1, n.Refused)
			require.Equal(t, []string{"4:honest", "4:honest", "4:honest"}, probed(res))
			n.Replay()
		})
	}
}

// If a forged commit was decided anyway, every node still ignores it.
func TestForgedCommitThatWasDecided(t *testing.T) {
	n := network(t, 1, &probe{data: []byte("honest")})
	n.Next()
	n.Next()
	block := *n.Blocks[1]
	block.Height, block.Time, block.Hash = 3, voteexttest.Time(3), []byte("three")
	for _, v := range n.Validators {
		res, err := v.App.FinalizeBlock(&block)
		require.NoError(t, err)
		require.Empty(t, probed(res))
		_, err = v.App.Commit()
		require.NoError(t, err)
	}
	require.EqualValues(t, 1, n.Tally().AbsentBlocks)
	require.EqualValues(t, 1, n.Tally().Last.SignedHeight)
}

func TestProposerLeavesExtensionsOut(t *testing.T) {
	n := network(t, 1, &probe{data: []byte("x")})
	n.Next()
	n.Next()
	n.Tamper = func(_ *voteexttest.Validator, txs [][]byte) [][]byte { return txs[1:] }
	require.Empty(t, probed(n.Next()))
	s := n.Tally()
	require.EqualValues(t, 1, s.AbsentBlocks)
	require.EqualValues(t, 3, s.LastAbsentHeight)
	require.Equal(t, n.Blocks[2].ProposerAddress, s.LastAbsentProposer)
	require.EqualValues(t, 2, s.Last.AppliedHeight)

	// Leaving out one validator counts against the total.
	n.Tamper = func(_ *voteexttest.Validator, txs [][]byte) [][]byte {
		c, err := types.DecodeCommitted(txs[0], 4)
		require.NoError(t, err)
		c.Votes[2] = types.CommittedExtension{}
		tx, err := types.EncodeCommitted(c)
		require.NoError(t, err)
		return append([][]byte{tx}, txs[1:]...)
	}
	require.Len(t, probed(n.Next()), 3)
	last := n.Tally().Last
	require.EqualValues(t, 1, last.Omitted)
	require.Equal(t, []int64{40, 30}, []int64{last.TotalPower, last.SignedPower})
	require.Zero(t, n.Refused)

	// The marker anywhere but in front is an ordinary bad transaction.
	n.Tamper = func(_ *voteexttest.Validator, txs [][]byte) [][]byte { return [][]byte{{1}, txs[0]} }
	require.Empty(t, probed(n.Next()))
	require.EqualValues(t, 2, n.Tally().AbsentBlocks)
}

func TestBadExtensionsDoNotStopBlocks(t *testing.T) {
	envelope := func(e types.Envelope) []byte {
		b, err := e.Marshal()
		require.NoError(t, err)
		return b
	}
	slot := func(slot, version uint32, data string) types.SlotData {
		return types.SlotData{Slot: slot, Version: version, Data: []byte(data)}
	}
	var captured []byte
	for name, tc := range map[string]struct {
		forge     func(height int64, honest []byte) []byte
		malformed bool
	}{
		"garbage":        {func(int64, []byte) []byte { return []byte("garbage") }, true},
		"nothing":        {func(int64, []byte) []byte { return nil }, false},
		"full of zeroes": {func(int64, []byte) []byte { return make([]byte, types.MaxExtensionBytes) }, true},
		"replay": {func(height int64, honest []byte) []byte {
			if captured == nil {
				captured = honest
			}
			return captured
		}, true},
		"other version": {func(h int64, _ []byte) []byte {
			return envelope(types.Envelope{Version: 2, Height: h, Slots: []types.SlotData{slot(7, 1, "lie")}})
		}, true},
		"repeated slot": {func(h int64, _ []byte) []byte {
			return envelope(types.Envelope{Version: 1, Height: h, Slots: []types.SlotData{slot(7, 1, "lie"), slot(7, 1, "lie")}})
		}, true},
		"too many slots": {func(h int64, _ []byte) []byte {
			e := types.Envelope{Version: 1, Height: h}
			for i := range uint32(types.MaxSlots + 1) {
				e.Slots = append(e.Slots, slot(i+1, 1, "lie"))
			}
			return envelope(e)
		}, true},
		"unknown field": {func(_ int64, honest []byte) []byte { return append(bytes.Clone(honest), 0x78, 1) }, true},
		"other slot version": {func(h int64, _ []byte) []byte {
			return envelope(types.Envelope{Version: 1, Height: h, Slots: []types.SlotData{slot(7, 2, "lie")}})
		}, false},
		"unknown slot": {func(h int64, _ []byte) []byte {
			return envelope(types.Envelope{Version: 1, Height: h, Slots: []types.SlotData{slot(99, 1, "lie")}})
		}, false},
		"slot over its limit": {func(h int64, _ []byte) []byte {
			return envelope(types.Envelope{Version: 1, Height: h, Slots: []types.SlotData{{Slot: 7, Version: 1, Data: make([]byte, 257)}}})
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			captured = nil
			n := network(t, 1, &probe{data: []byte("honest")})
			// Even two of the four, more than a third, cannot stop the chain.
			n.Validators[0].Forge, n.Validators[1].Forge = tc.forge, tc.forge
			n.Next()
			n.Next()
			require.Equal(t, []string{"2:honest", "2:honest"}, probed(n.Next()))
			last := n.Tally().Last
			require.EqualValues(t, 4, last.Verified)
			if tc.malformed {
				require.EqualValues(t, 2, last.Malformed)
			} else {
				require.Zero(t, last.Malformed)
			}
			require.Zero(t, n.Refused)
			n.Replay()
		})
	}
}

func TestOversizedExtension(t *testing.T) {
	big := func(int64, []byte) []byte { return make([]byte, types.MaxExtensionBytes+1) }
	n := network(t, 1, &probe{data: []byte("honest")})
	liar := n.Validators[1]
	liar.Forge = big
	n.Next()
	// The precommit was refused, as if the validator was absent.
	require.Len(t, probed(n.Next()), 3)
	require.Zero(t, n.Tally().Last.Omitted)
	require.EqualValues(t, 3, n.Tally().Last.Verified)

	// A late precommit is never shown to the application, so the proposer
	// finds the extension in its commit.
	liar.Late = true
	n.Next()
	require.Len(t, probed(n.Next()), 3)
	require.EqualValues(t, 1, n.Tally().Last.Omitted)
	require.Zero(t, n.Refused)

	liar.Forge, liar.BadSignature = nil, true
	n.Next()
	require.Len(t, probed(n.Next()), 3)
	require.EqualValues(t, 1, n.Tally().Last.Omitted)
	require.Zero(t, n.Refused)
	n.Replay()
}

func TestBrokenSlot(t *testing.T) {
	for name, broken := range map[string]*probe{
		"extend fails":     {extend: func() ([]byte, error) { return nil, errors.New("no") }},
		"extend panics":    {extend: func() ([]byte, error) { panic("no") }},
		"extend too large": {extend: func() ([]byte, error) { return make([]byte, 257), nil }},
	} {
		t.Run(name, func(t *testing.T) {
			n := network(t, 1, broken, &probe{data: []byte("fine")})
			n.Next()
			require.Equal(t, []string{"1:fine", "1:fine"}, probed(n.Next()))
		})
	}
	for name, apply := range map[string]func(types.Votes) error{
		"apply fails":  func(types.Votes) error { return errors.New("no") },
		"apply panics": func(types.Votes) error { panic("no") },
	} {
		t.Run(name, func(t *testing.T) {
			n := network(t, 1, &probe{data: []byte("x"), apply: apply})
			n.Next()
			require.Empty(t, probed(n.Next(paramsTx(t, n, 5))), "the events go with the writes")
			slots := n.Tally().Last.Slots
			require.True(t, slots[len(slots)-1].Failed)
			require.False(t, slots[0].Failed)
		})
	}
}

func TestNoRoomForExtensions(t *testing.T) {
	n := network(t, 1, &probe{data: []byte("x")})
	n.Next()
	tx := paramsTx(t, n, 7)
	room := cmttypes.ComputeProtoSizeForTxs([]cmttypes.Tx{tx})
	n.MaxTxBytes = room
	n.Next(tx)
	require.Equal(t, [][]byte{tx}, n.Blocks[1].Txs)
	require.EqualValues(t, 1, n.Tally().AbsentBlocks)

	// With room for both but not for a second transaction, the extensions
	// come first and the limit still holds, which the network checks.
	n.MaxTxBytes = 1 << 20
	n.Next()
	n.MaxTxBytes = room + cmttypes.ComputeProtoSizeForTxs([]cmttypes.Tx{n.Blocks[2].Txs[0]}) + 4
	n.Next(tx, paramsTx(t, n, 8))
	require.Len(t, n.Blocks[3].Txs, 2)
	require.Equal(t, tx, n.Blocks[3].Txs[1])
}

// The power that counts is the one of the height that was signed.
func TestPowerOfTheSignedHeight(t *testing.T) {
	n := network(t, 1, &probe{data: []byte("x")})
	n.Next()
	n.Validators[0].Power = 1000
	n.Validators[1].Power = 11
	n.Next()
	require.EqualValues(t, 40, n.Tally().Last.TotalPower)
	n.Next()
	require.EqualValues(t, 1031, n.Tally().Last.TotalPower)
}

func TestCommittedBytesAreNeverATransaction(t *testing.T) {
	n := network(t, 1, &probe{data: []byte("x")})
	n.Next()
	n.Next()
	a := n.Validators[0].App
	tx := n.Blocks[1].Txs[0]
	_, err := a.TxConfig.TxDecoder()(tx)
	require.Error(t, err)
	res, err := a.CheckTx(&abci.RequestCheckTx{Tx: tx, Type: abci.CheckTxType_New})
	require.NoError(t, err)
	require.NotZero(t, res.Code)
}

func TestRandomBytes(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	valid, err := (&types.Envelope{Version: 1, Height: 5, Slots: []types.SlotData{{Slot: 1, Version: 1, Data: []byte("abc")}, {Slot: 2, Version: 1, Data: []byte("d")}}}).Marshal()
	require.NoError(t, err)
	committed, err := types.EncodeCommitted(types.CommittedExtensions{Version: 1, Height: 5, Votes: []types.CommittedExtension{{Extension: valid, Signature: []byte("s")}, {}}})
	require.NoError(t, err)
	for range 50_000 {
		b, c := bytes.Clone(valid), bytes.Clone(committed)
		for range 1 + r.Intn(4) {
			b[r.Intn(len(b))] = byte(r.Intn(256))
			c[16+r.Intn(len(c)-16)] = byte(r.Intn(256))
		}
		if e, err := types.DecodeEnvelope(b, 5); err == nil {
			again, err := e.Marshal()
			require.NoError(t, err)
			require.Equal(t, b, again)
		}
		if d, err := types.DecodeCommitted(c, 2); err == nil {
			again, err := types.EncodeCommitted(d)
			require.NoError(t, err)
			require.Equal(t, c, again)
		}
	}
}

func TestGenesis(t *testing.T) {
	n := network(t, 1, &probe{data: []byte("x")})
	n.Next()
	n.Next()
	a := n.Validators[0].App
	g, err := a.VoteExt.ExportGenesis(a.Committed(t))
	require.NoError(t, err)
	require.NoError(t, g.Validate())
	require.EqualValues(t, 1, g.Status.Last.SignedHeight)
	for name, change := range map[string]func(*types.Status){
		"applied height": func(s *types.Status) { s.Last.AppliedHeight += 1 },
		"power":          func(s *types.Status) { s.Last.SignedPower = s.Last.TotalPower + 1 },
		"absent":         func(s *types.Status) { s.AbsentBlocks = 1 },
		"proposer":       func(s *types.Status) { s.LastAbsentProposer = []byte{1} },
	} {
		s := g.Status
		change(&s)
		require.Error(t, types.GenesisState{Status: s}.Validate(), name)
	}

	bz, err := (&types.QueryStatusRequest{}).Marshal()
	require.NoError(t, err)
	res, err := a.Query(context.Background(), &abci.RequestQuery{Path: "/pledge.voteext.v1.Query/Status", Data: bz})
	require.NoError(t, err)
	var status types.QueryStatusResponse
	require.NoError(t, status.Unmarshal(res.Value))
	require.Equal(t, g.Status, status.Status)
	require.Len(t, status.Slots, 3)
	total := uint32(0)
	for _, s := range status.Slots {
		total += s.MaxBytes + 16
	}
	require.Less(t, total, uint32(types.MaxExtensionBytes-16), "full slots fit into one extension")
}

// x/staking may forget a validator that has just left, or name another key for
// it. Its extension is then left out, and one that a proposer puts in anyway
// is refused.
func TestUnknownKey(t *testing.T) {
	for name, change := range map[string]func(keys voteexttest.Keys, address string){
		"forgotten": func(keys voteexttest.Keys, address string) { delete(keys, address) },
		"changed": func(keys voteexttest.Keys, address string) {
			for other, key := range keys {
				if other != address {
					keys[address] = key
					return
				}
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			n := network(t, 1, &probe{data: []byte("x")})
			n.Next()
			n.Next()
			gone := n.Validators[1]
			for _, v := range n.Validators {
				change(v.App.Keys, string(gone.Address()))
			}
			require.Len(t, probed(n.Next()), 3)
			last := n.Tally().Last
			require.EqualValues(t, 1, last.Omitted)
			require.EqualValues(t, 40, last.TotalPower)
			require.Zero(t, n.Refused)
		})
	}
}

// A chain that starts again from an export is past the enable height at once,
// but its first block has no commit before it.
func TestStartAboveTheEnableHeight(t *testing.T) {
	n := voteexttest.NewNetwork(t, voteexttest.Config{
		Powers: []int64{10, 10, 10}, EnableHeight: 50, InitialHeight: 100,
		Slots: func(int) []types.Slot { return []types.Slot{&probe{data: []byte("x")}} },
	})
	require.Empty(t, probed(n.Next()))
	require.Zero(t, n.Tally().Last.TotalPower)
	require.Equal(t, []string{"100:x", "100:x", "100:x"}, probed(n.Next()))
	require.Zero(t, n.Refused)
	n.Replay()
}

// What a validator does for one proposal, with full extensions of 50
// validators. The block that follows repeats it once.
func BenchmarkProcessProposal(b *testing.B) {
	n := voteexttest.NewNetwork(b, voteexttest.Config{
		Powers: slices.Repeat([]int64{10}, 50), EnableHeight: 1,
		Slots: func(int) []types.Slot { return []types.Slot{&probe{data: make([]byte, 256)}} },
	})
	for _, v := range n.Validators {
		v.Forge = func(h int64, _ []byte) []byte {
			e, err := (&types.Envelope{Version: 1, Height: h, Slots: []types.SlotData{{Slot: 99, Version: 1, Data: make([]byte, types.MaxExtensionBytes-32)}}}).Marshal()
			require.NoError(b, err)
			return e
		}
	}
	for range 3 {
		n.Next()
	}
	block := n.Blocks[2]
	b.SetBytes(int64(len(block.Txs[0])))
	for b.Loop() {
		res, err := n.Validators[0].App.ProcessProposal(&abci.RequestProcessProposal{
			Height: block.Height, Time: block.Time, Txs: block.Txs, ProposedLastCommit: block.DecidedLastCommit, Hash: block.Hash, ProposerAddress: block.ProposerAddress,
		})
		require.NoError(b, err)
		require.True(b, res.IsAccepted())
	}
}
