package keeper_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/topics/types"
)

// busy has every kind of entry and command, and a pruned beginning.
func busy(t *testing.T) *fixture {
	f := withTopic(t, func(s *types.Topic) { s.RetainEntries = 6 })
	f.enqueue(testMsg("old", "succeed"))
	f.execute("old")
	f.publish("fact")
	f.enqueue(testMsg("no", "reject"))
	f.execute("no")
	f.enqueue(testMsg("half", "succeed"))
	f.enqueue(testMsg("waits", "retry"))
	f.execute("waits")
	f.execute("half")
	require.NoError(t, f.k.EndBlocker(f.ctx))
	require.EqualValues(t, 3, f.topic().FirstSequence)
	return f
}

func TestGenesisRoundTrip(t *testing.T) {
	f := busy(t)
	g := f.export()
	n := bare(t)
	require.NoError(t, n.k.InitGenesis(n.ctx, g))
	require.Equal(t, g, n.export())

	// The restored module remembers every ID and goes on with the queue.
	require.True(t, n.enqueue(testMsg("old", "succeed")).Existing)
	_, err := n.msg.Enqueue(n.ctx, testMsg("old", "reject"))
	require.ErrorIs(t, err, pledgeway.ErrConflict)
	require.EqualValues(t, 3, n.publish("fact"))
	require.EqualValues(t, 2, n.execute("waits").Attempts)
	n.enqueue(testMsg("new", "succeed"))
	require.Equal(t, succeeded, n.execute("new").State)
	require.EqualValues(t, 3, n.count("r1"))
	require.NoError(t, n.k.EndBlocker(n.ctx))
	require.EqualValues(t, 5, n.topic().FirstSequence)
	n.export()
}

func TestGenesisRefusesInconsistentState(t *testing.T) {
	g := busy(t).export()
	raw, err := g.Marshal()
	require.NoError(t, err)
	find := func(g *types.GenesisState, id string) *types.Command {
		for i := range g.Commands {
			if g.Commands[i].CommandId == id {
				return &g.Commands[i]
			}
		}
		panic(id)
	}
	for name, edit := range map[string]func(*types.GenesisState){
		"no params":        func(g *types.GenesisState) { g.Params = types.Params{} },
		"repeated topic":   func(g *types.GenesisState) { g.Topics = append(g.Topics, g.Topics[0]) },
		"no owner":         func(g *types.GenesisState) { g.Topics[0].Owner = "" },
		"hole":             func(g *types.GenesisState) { g.Entries = g.Entries[1:] },
		"repeated entry":   func(g *types.GenesisState) { g.Entries[1] = g.Entries[0] },
		"sequence too low": func(g *types.GenesisState) { g.Topics[0].NextSequence-- },
		"changed payload":  func(g *types.GenesisState) { g.Entries[0].Payload = []byte("x") },
		"orphan entry":     func(g *types.GenesisState) { g.Entries[1].CommandId = "ghost" },
		"missing command":  func(g *types.GenesisState) { g.Commands = g.Commands[:1] },
		"changed body":     func(g *types.GenesisState) { find(g, "old").Body = testBody("r9", "succeed") },
		"changed result":   func(g *types.GenesisState) { find(g, "no").State = succeeded },
		"reopened command": func(g *types.GenesisState) { find(g, "half").State = pending },
		"pending with no entry": func(g *types.GenesisState) {
			c := find(g, "old")
			c.State, c.ResultSequence, c.ResolvedHeight, c.Effects = pending, 0, 0, nil
		},
		"shared sequence":     func(g *types.GenesisState) { find(g, "no").ResultSequence = find(g, "half").ResultSequence },
		"repeated operation":  func(g *types.GenesisState) { g.Operations = append(g.Operations, g.Operations[0]) },
		"operation no digest": func(g *types.GenesisState) { g.Operations[0].Digest = nil },
		"zero test count":     func(g *types.GenesisState) { g.TestCounts[0].Count = 0 },
	} {
		var changed types.GenesisState
		require.NoError(t, changed.Unmarshal(raw))
		require.NoError(t, changed.Validate())
		edit(&changed)
		n := bare(t)
		require.Error(t, n.k.InitGenesis(n.ctx, changed), name)
	}
}
