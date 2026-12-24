package ceremony

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/drand/kyber/sign/schnorr"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/randomness/beacon"
	"github.com/terra-money/core/v2/x/randomness/types"
)

// fault changes what the faulty contributor posts. A nil answer posts nothing.
type fault func(t *testing.T, secret, phase string, message []byte) []byte

type faultyBoard struct {
	Board
	change func(phase string, message []byte) []byte
}

func (b faultyBoard) Post(phase string, index uint32, message []byte) error {
	if message = b.change(phase, message); message == nil {
		return nil
	}
	return b.Board.Post(phase, index, message)
}

// spoil gives member 0 a share that does not decrypt, under a good signature.
func spoil(t *testing.T, secret string, message []byte) []byte {
	d, err := decodeDeals(message)
	require.NoError(t, err)
	for i := range d.Deals {
		if d.Deals[i].ShareIndex == 0 {
			d.Deals[i].EncryptedShare[len(d.Deals[i].EncryptedShare)-1] ^= 1
		}
	}
	key, err := decodeScalar(secret)
	require.NoError(t, err)
	d.Signature, err = schnorr.NewScheme(suite).Sign(key, d.Hash())
	require.NoError(t, err)
	return encodeDeals(d)
}

type outcome struct {
	epoch types.Epoch
	file  *beacon.KeyFile
	err   error
}

func members(t *testing.T, n, threshold int) (Group, []string) {
	g := Group{ChainID: "Pledgeway-test", Epoch: 1, ActivationHeight: 5, RoundInterval: 3, Threshold: uint32(threshold), Session: NewSession()}
	secrets := make([]string, n)
	for i := range n {
		secret, public, err := NewContributor()
		require.NoError(t, err)
		secrets[i] = secret
		g.Members = append(g.Members, Member{Index: uint32(i), Validator: sdk.ConsAddress(fmt.Appendf(nil, "validator%011d", i)).String(), PublicKey: public})
	}
	return g, secrets
}

// hold runs a ceremony of four with a threshold of three. The last contributor
// is faulty when there is a fault.
func hold(t *testing.T, f fault) (Group, []outcome) {
	g, secrets := members(t, 4, 3)
	board, out := Dir(t.TempDir()), make([]outcome, 4)
	var wg sync.WaitGroup
	for i := range 4 {
		var b Board = board
		if i == 3 && f != nil {
			b = faultyBoard{board, func(phase string, message []byte) []byte { return f(t, secrets[3], phase, message) }}
		}
		wg.Go(func() {
			out[i].epoch, out[i].err = Run(context.Background(), g, secrets[i], b, 2*time.Second, func(k beacon.KeyFile) error {
				out[i].file = &k
				return nil
			})
		})
	}
	wg.Wait()
	return g, out
}

// Whatever the fourth contributor does, the honest three get one key, and any
// three confirmed holders sign with it.
func TestFourContributorsOneFaulty(t *testing.T) {
	never := func(*testing.T, string, string, []byte) []byte { return nil }
	for name, c := range map[string]struct {
		fault    fault
		excluded bool
	}{
		"honest": {},
		"absent": {fault: never, excluded: true},
		"garbage": {excluded: true, fault: func(_ *testing.T, _, _ string, _ []byte) []byte {
			return []byte(`{"from":0,"commitments":["zz"]}`)
		}},
		"bad share, never justified": {excluded: true, fault: func(t *testing.T, secret, phase string, m []byte) []byte {
			switch phase {
			case phaseDeal:
				return spoil(t, secret, m)
			case phaseJustify:
				return []byte("null")
			}
			return m
		}},
		"bad share, justified": {fault: func(t *testing.T, secret, phase string, m []byte) []byte {
			if phase == phaseDeal {
				return spoil(t, secret, m)
			}
			return m
		}},
		"unsigned deal": {excluded: true, fault: func(_ *testing.T, _, phase string, m []byte) []byte {
			var d dealsJSON
			if phase != phaseDeal || json.Unmarshal(m, &d) != nil {
				return m
			}
			d.Signature[0] ^= 1
			return encode(d)
		}},
		"silent after dealing": {excluded: true, fault: func(_ *testing.T, _, phase string, m []byte) []byte {
			if phase == phaseDeal {
				return m
			}
			return nil
		}},
		"confirms another key": {excluded: true, fault: func(_ *testing.T, _, phase string, m []byte) []byte {
			if phase == phaseConfirm {
				return []byte(`{"key_id":"00","signature":"00"}`)
			}
			return m
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g, out := hold(t, c.fault)
			want := []uint32{0, 1, 2, 3}
			if c.excluded {
				want = want[:3]
			}
			message := types.RoundMessage{ChainId: g.ChainID, Epoch: 1, KeyId: out[0].epoch.KeyId, Round: 7}.SignBytes()
			shares := map[uint32]beacon.Share{}
			for i := range out[:3] {
				require.NoError(t, out[i].err)
				require.Equal(t, out[0].epoch, out[i].epoch)
			}
			var indices []uint32
			for i, p := range out[0].epoch.Participants {
				indices = append(indices, p.Index)
				keys, err := beacon.NewKeys(g.ChainID, *out[p.Index].file)
				require.NoError(t, err)
				s, err := keys.Sign(1, message)
				require.NoError(t, err)
				require.NoError(t, beacon.Verify(out[0].epoch.Participants[i].PublicShare, message, s))
				shares[p.Index] = beacon.Share{Index: p.Index, Signature: s}
			}
			require.Equal(t, want, indices)
			var first []byte
			for skip := range uint32(4) {
				var subset []beacon.Share
				for _, i := range want {
					if i != skip {
						subset = append(subset, shares[i])
					}
				}
				if len(subset) < 3 {
					continue
				}
				signature, err := beacon.Recover(subset, 3)
				require.NoError(t, err)
				require.NoError(t, beacon.Verify(out[0].epoch.Key.Public(), message, signature))
				if first == nil {
					first = signature
				}
				require.Equal(t, first, signature)
			}
			require.NotNil(t, first)
		})
	}
}

// With two of four gone nobody gets a key.
func TestTooFewContributors(t *testing.T) {
	g, secrets := members(t, 4, 3)
	board := Dir(t.TempDir())
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Go(func() {
			_, errs[i] = Run(context.Background(), g, secrets[i], board, time.Second, func(beacon.KeyFile) error { return nil })
		})
	}
	wg.Wait()
	for _, err := range errs {
		require.Error(t, err)
	}
}

func TestGroupAndBoardChecks(t *testing.T) {
	good, secrets := members(t, 4, 3)
	none := func(beacon.KeyFile) error { return errors.New("not reached") }
	for name, change := range map[string]func(*Group){
		"half is enough":       func(g *Group) { g.Threshold = 2 },
		"more than there are":  func(g *Group) { g.Threshold = 5 },
		"no session":           func(g *Group) { g.Session = "" },
		"indices out of order": func(g *Group) { g.Members[1].Index = 0 },
		"one key twice":        func(g *Group) { g.Members[1].PublicKey = g.Members[0].PublicKey },
		"one validator twice":  func(g *Group) { g.Members[1].Validator = g.Members[0].Validator },
		"no validator":         func(g *Group) { g.Members[1].Validator = "x" },
		"not a point":          func(g *Group) { g.Members[1].PublicKey = "00" },
		"not a member":         func(g *Group) { g.Members[0].PublicKey = mustPublic(t) },
	} {
		g := good
		g.Members = slices.Clone(good.Members)
		change(&g)
		_, err := Run(context.Background(), g, secrets[0], Dir(t.TempDir()), 0, none)
		require.Error(t, err, name)
		require.NotContains(t, err.Error(), "not reached", name)
	}

	board := Dir(t.TempDir())
	require.NoError(t, board.Post(phaseDeal, 1, []byte("a")))
	require.ErrorIs(t, board.Post(phaseDeal, 1, []byte("b")), os.ErrExist)
	require.NoError(t, os.WriteFile(filepath.Join(string(board), phaseDeal+"-2.json"), make([]byte, maxMessageBytes+1), 0o600))
	got, err := board.Read(phaseDeal)
	require.NoError(t, err)
	require.Equal(t, map[uint32][]byte{1: []byte("a")}, got)
}

func mustPublic(t *testing.T) string {
	_, public, err := NewContributor()
	require.NoError(t, err)
	return public
}
