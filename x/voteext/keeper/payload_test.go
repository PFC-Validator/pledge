package keeper_test

import (
	"errors"
	"fmt"
	"testing"

	cmttypes "github.com/cometbft/cometbft/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/voteext/types"
	"github.com/terra-money/core/v2/x/voteext/voteexttest"
)

// carrier is a probe whose proposers may bring "ok", or any number of zeros.
type carrier struct {
	probe
	carry func(limit int) ([]byte, error)
	check func([]byte) error
	apply func() error
}

func (c *carrier) Carry(_ sdk.Context, limit int) ([]byte, error) { return c.carry(limit) }

func (c *carrier) CheckPayload(_ sdk.Context, data []byte) error {
	if c.check != nil {
		return c.check(data)
	}
	if string(data) != "ok" && data[0] != 0 {
		return errors.New("nobody agreed on this")
	}
	return nil
}

func (c *carrier) ApplyPayload(ctx sdk.Context, data []byte) error {
	ctx.EventManager().EmitEvent(sdk.NewEvent("probe", sdk.NewAttribute("height", "payload"), sdk.NewAttribute("data", fmt.Sprint(len(data)))))
	if c.apply != nil {
		return c.apply()
	}
	return nil
}

func carriers(t *testing.T, c *carrier) *voteexttest.Network {
	c.data = []byte("x")
	return voteexttest.NewNetwork(t, voteexttest.Config{
		Powers: []int64{10, 10, 10, 10}, EnableHeight: 1, Slots: func(int) []types.Slot { return []types.Slot{c} },
	})
}

func TestPayload(t *testing.T) {
	ok := func(int) ([]byte, error) { return []byte("ok"), nil }
	c := &carrier{carry: ok}
	n := carriers(t, c)
	n.Next()
	require.Equal(t, []string{"payload:2", "1:x", "1:x", "1:x", "1:x"}, probed(n.Next()), "the payload goes before the votes")
	require.EqualValues(t, 2, n.Tally().Last.PayloadBytes)

	// Whatever goes wrong while a payload is made, the extensions still go into
	// the block.
	for name, carry := range map[string]func(int) ([]byte, error){
		"nothing": func(int) ([]byte, error) { return nil, nil },
		"error":   func(int) ([]byte, error) { return []byte("ok"), errors.New("no") },
		"panic":   func(int) ([]byte, error) { panic("no") },
		"refused": func(int) ([]byte, error) { return []byte("bad"), nil },
		"too big": func(limit int) ([]byte, error) { return make([]byte, limit+1), nil },
	} {
		c.carry = carry
		require.Len(t, probed(n.Next()), 4, name)
		require.Zero(t, n.Tally().Last.PayloadBytes, name)
	}
	require.Zero(t, n.Refused)

	// It fills no more than its limit and half of the block.
	c.carry = func(limit int) ([]byte, error) { return make([]byte, limit), nil }
	n.Next()
	require.EqualValues(t, types.MaxPayloadBytes, n.Tally().Last.PayloadBytes)
	n.MaxTxBytes = 20_000
	tx := paramsTx(t, n, 9)
	n.Next(tx)
	require.Equal(t, tx, n.Blocks[len(n.Blocks)-1].Txs[1])
	require.InDelta(t, 9_800, n.Tally().Last.PayloadBytes, 200)
	c.carry = func(limit int) ([]byte, error) { return make([]byte, limit), nil }
	n.MaxTxBytes = cmttypes.ComputeProtoSizeForTxs([]cmttypes.Tx{n.Blocks[1].Txs[0]}) + 1
	n.Next()
	require.Len(t, n.Blocks[len(n.Blocks)-1].Txs, 1)

	// A module that cannot use a payload loses its writes, and its votes count.
	n.MaxTxBytes, c.carry = 1<<20, ok
	for _, apply := range []func() error{func() error { return errors.New("no") }, func() error { panic("no") }} {
		c.apply = apply
		require.Len(t, probed(n.Next()), 4)
		slots := n.Tally().Last.Slots
		require.True(t, slots[len(slots)-1].Failed)
	}
}

// The others refuse a block with a payload that is not agreed, for a slot that
// takes none, or in the wrong shape.
func TestForgedPayloads(t *testing.T) {
	c := &carrier{carry: func(int) ([]byte, error) { return nil, nil }}
	n := carriers(t, c)
	n.Next()
	good := types.SlotData{Slot: 7, Version: 1, Data: []byte("ok")}
	forge := func(payloads ...types.SlotData) int {
		refused := n.Refused
		n.Tamper = func(_ *voteexttest.Validator, txs [][]byte) [][]byte {
			n.Tamper = nil
			committed, err := types.DecodeCommitted(txs[0], 4)
			require.NoError(t, err)
			committed.Payloads = payloads
			tx, err := types.EncodeCommitted(committed)
			require.NoError(t, err)
			return append([][]byte{tx}, txs[1:]...)
		}
		require.Contains(t, probed(n.Next()), fmt.Sprintf("%d:x", n.Height-1))
		return n.Refused - refused
	}
	require.Zero(t, forge(good))
	for name, payloads := range map[string][]types.SlotData{
		"not agreed":      {{Slot: 7, Version: 1, Data: []byte("bad")}},
		"other version":   {{Slot: 7, Version: 2, Data: []byte("ok")}},
		"unknown slot":    {{Slot: 6, Version: 1, Data: []byte("ok")}},
		"without carrier": {{Slot: types.SlotPrices, Version: 1, Data: []byte("ok")}},
		"empty":           {{Slot: 7, Version: 1}},
		"twice":           {good, good},
		"too large":       {{Slot: 7, Version: 1, Data: make([]byte, types.MaxPayloadBytes+1)}},
	} {
		require.Equal(t, 1, forge(payloads...), name)
	}
	c.check = func([]byte) error { panic("no") }
	require.Equal(t, 1, forge(good), "panic")
}
