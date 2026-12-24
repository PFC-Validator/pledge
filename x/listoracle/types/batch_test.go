package types

import (
	"bytes"
	"fmt"
	"math/rand"
	"testing"

	"github.com/stretchr/testify/require"
)

func batch(n int) (changes []Change) {
	for i := range n {
		changes = append(changes, Change{Network: "eip155:1", Address: []byte{1}, Record: fmt.Sprintf("r%05d", i), Category: "c", Operation: Operation_OPERATION_ADD})
	}
	return changes
}

func TestChunks(t *testing.T) {
	const size = 2*chunkChanges + 5
	chunks, hash, err := Chunks(batch(size))
	require.NoError(t, err)
	require.Len(t, chunks, 3)
	load := Load{Source: "a/b", Next: hash, Remaining: size}

	// The rest of the changes makes the rest of the chain.
	rest, next, err := Chunks(batch(size)[chunkChanges:])
	require.NoError(t, err)
	require.Equal(t, chunks[1:], rest)
	after, err := load.Follow(chunks[:1])
	require.NoError(t, err)
	require.Equal(t, next, after.Next)
	require.EqualValues(t, chunkChanges+5, after.Remaining)
	after, err = after.Follow(chunks[1:])
	require.NoError(t, err)
	require.Zero(t, after.Remaining)
	_, err = after.Follow(chunks[:1])
	require.Error(t, err, "nothing is left")

	_, err = load.Follow(chunks[1:])
	require.Error(t, err, "a chunk was skipped")
	_, err = load.Follow([]Chunk{chunks[0], chunks[0]})
	require.Error(t, err, "a chunk came twice")
	short := load
	short.Remaining = chunkChanges
	_, err = short.Follow(chunks[:1])
	require.Error(t, err, "the agreed count is wrong")
	changed := Chunk{Next: chunks[0].Next, Changes: append([]Change(nil), chunks[0].Changes...)}
	changed.Changes[7].Category = "d"
	_, err = load.Follow([]Chunk{changed})
	require.Error(t, err)

	// Validators may agree on nonsense, but it does not get into the state.
	nonsense, hash, err := Chunks([]Change{{Network: "x"}})
	require.NoError(t, err)
	_, err = Load{Next: hash, Remaining: 1}.Follow(nonsense)
	require.Error(t, err)
}

func TestPayloadDecoding(t *testing.T) {
	chunks, _, err := Chunks(batch(MaxPayloadChanges))
	require.NoError(t, err)
	encode := func(p Payload) []byte {
		b, err := p.Marshal()
		require.NoError(t, err)
		return b
	}
	valid := encode(Payload{Sources: []SourceChunks{{Source: "a/a", Chunks: chunks[:1]}, {Source: "a/b", Chunks: chunks[1:]}}})
	_, err = DecodePayload(valid)
	require.NoError(t, err)
	for name, p := range map[string]Payload{
		"nothing":        {},
		"no chunks":      {Sources: []SourceChunks{{Source: "a/b"}}},
		"empty chunk":    {Sources: []SourceChunks{{Source: "a/b", Chunks: []Chunk{{}}}}},
		"long chunk":     {Sources: []SourceChunks{{Source: "a/b", Chunks: []Chunk{{Changes: batch(chunkChanges + 1)}}}}},
		"out of order":   {Sources: []SourceChunks{{Source: "a/b", Chunks: chunks[:1]}, {Source: "a/a", Chunks: chunks[:1]}}},
		"repeated":       {Sources: []SourceChunks{{Source: "a/b", Chunks: chunks[:1]}, {Source: "a/b", Chunks: chunks[:1]}}},
		"too many":       {Sources: []SourceChunks{{Source: "a/a", Chunks: chunks[:1]}, {Source: "a/b", Chunks: chunks}}},
		"empty and last": {Sources: []SourceChunks{{Source: "a/b", Chunks: append(append([]Chunk(nil), chunks[:1]...), Chunk{})}}},
	} {
		_, err := DecodePayload(encode(p))
		require.Error(t, err, name)
	}
	r := rand.New(rand.NewSource(1))
	small := encode(Payload{Sources: []SourceChunks{{Source: "a/a", Chunks: []Chunk{{Changes: batch(2)}}}}})
	for range 20_000 {
		c := bytes.Clone(small)
		c[r.Intn(len(c))] = byte(r.Intn(256))
		if sources, err := DecodePayload(c); err == nil {
			require.Equal(t, c, encode(Payload{Sources: sources}))
		}
	}
}
