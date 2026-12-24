package keeper_test

import (
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/cosmos/cosmos-sdk/types/query"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/topics/types"
)

func TestTopicAuthorityAndAssignedFields(t *testing.T) {
	f := newFixture(t)
	s := settings()
	s.Owner, s.NextSequence, s.FirstSequence, s.PolicyVersion = stranger, 50, 40, 9
	create := func(who string, s types.Topic) error {
		_, err := f.msg.CreateTopic(f.ctx, &types.MsgCreateTopic{Owner: who, Topic: s})
		return err
	}
	require.ErrorIs(t, create(stranger, s), pledgeway.ErrUnauthorized)
	other := s
	other.Id = "nobody/x"
	require.ErrorIs(t, create(owner, other), pledgeway.ErrNotFound)
	require.NoError(t, create(owner, s))
	require.ErrorIs(t, create(owner, s), pledgeway.ErrConflict)
	got := f.topic()
	require.Equal(t, []any{owner, uint64(1), uint64(1), uint64(1)}, []any{got.Owner, got.NextSequence, got.FirstSequence, got.PolicyVersion})

	f.publish("one")
	_, err := f.msg.UpdateTopic(f.ctx, &types.MsgUpdateTopic{Owner: stranger, Topic: s})
	require.ErrorIs(t, err, pledgeway.ErrUnauthorized)
	res, err := f.msg.UpdateTopic(f.ctx, &types.MsgUpdateTopic{Owner: owner, Topic: s})
	require.NoError(t, err)
	require.EqualValues(t, 2, res.PolicyVersion)
	got = f.topic()
	require.Equal(t, []any{owner, uint64(2), uint64(1), uint64(2)}, []any{got.Owner, got.NextSequence, got.FirstSequence, got.PolicyVersion})
	s.Visibility = types.Visibility_VISIBILITY_RESTRICTED
	_, err = f.msg.UpdateTopic(f.ctx, &types.MsgUpdateTopic{Owner: owner, Topic: s})
	require.ErrorContains(t, err, "visibility cannot change")
}

func TestTopicLimits(t *testing.T) {
	f := newFixture(t)
	for name, edit := range map[string]func(*types.Topic){
		"no visibility":    func(s *types.Topic) { s.Visibility = 0 },
		"unknown mode":     func(s *types.Topic) { s.Visibility = 7 },
		"no name":          func(s *types.Topic) { s.Id = "acme" },
		"long name":        func(s *types.Topic) { s.Id = "acme/" + strings.Repeat("a", 65) },
		"repeated account": func(s *types.Topic) { s.Executors = []string{worker, worker} },
		"bad reader":       func(s *types.Topic) { s.Readers = []string{"me"} },
		"bad schema":       func(s *types.Topic) { s.Schemas = []string{"invoice"} },
		"bad handler":      func(s *types.Topic) { s.Handlers = []string{"a/b"} },
		"long archive":     func(s *types.Topic) { s.Archive = strings.Repeat("a", 513) },
		"broken archive":   func(s *types.Topic) { s.Archive = "\xff" },
		"long list": func(s *types.Topic) {
			for i := range 65 {
				s.Denied = append(s.Denied, addr(fmt.Sprint(i)))
			}
		},
	} {
		s := settings()
		edit(&s)
		_, err := f.msg.CreateTopic(f.ctx, &types.MsgCreateTopic{Owner: owner, Topic: s})
		require.Error(t, err, name)
	}
	require.Empty(t, f.export().Topics)
}

func TestPublishEvent(t *testing.T) {
	f := withTopic(t, nil)
	m := types.MsgPublishEvent{Publisher: erp, OperationId: "op", Topic: topicID, Schema: schema, Payload: []byte("fact")}
	send := func(m types.MsgPublishEvent) (uint64, error) {
		res, err := f.msg.PublishEvent(f.ctx, &m)
		if err != nil {
			return 0, err
		}
		return res.Sequence, nil
	}
	for i := 0; i < 2; i++ {
		seq, err := send(m)
		require.NoError(t, err)
		require.EqualValues(t, 1, seq)
	}
	changed := m
	changed.Payload = []byte("other")
	_, err := send(changed)
	require.ErrorIs(t, err, pledgeway.ErrConflict)

	for name, edit := range map[string]func(*types.MsgPublishEvent){
		"not a publisher":  func(m *types.MsgPublishEvent) { m.Publisher = worker },
		"unlisted schema":  func(m *types.MsgPublishEvent) { m.Schema = "invoice/2" },
		"long payload":     func(m *types.MsgPublishEvent) { m.Payload = make([]byte, 16_385) },
		"wrong commitment": func(m *types.MsgPublishEvent) { m.Commitment = make([]byte, 32) },
		"no operation ID":  func(m *types.MsgPublishEvent) { m.OperationId = "" },
	} {
		bad := m
		bad.OperationId = "op-2"
		edit(&bad)
		_, err := send(bad)
		require.Error(t, err, name)
	}
	all := f.replay(0, 0)
	require.Len(t, all, 1)
	require.Equal(t, types.Entry{
		Topic: topicID, Sequence: 1, Kind: types.EntryKind_ENTRY_KIND_EVENT, Publisher: erp, Schema: schema,
		Payload: []byte("fact"), Commitment: pledgeway.Hash([]byte("fact")), Height: 10, UnixTime: 1_000,
	}, all[0])
	committed := f.events(types.EventEntryCommitted)
	require.Len(t, committed, 1)
	require.Equal(t, "op", attribute(committed[0], "operation_id"))
}

// TP3: nothing the chain stores or reports holds a restricted payload.
func TestRestrictedTopic(t *testing.T) {
	f := withTopic(t, func(s *types.Topic) { s.Visibility = types.Visibility_VISIBILITY_RESTRICTED })
	const secret = "supplier-bank-account-4711"
	before := f.export()
	m := types.MsgPublishEvent{Publisher: erp, OperationId: "op", Topic: topicID, Schema: schema, Payload: []byte(secret), Commitment: pledgeway.Hash([]byte(secret))}
	_, err := f.msg.PublishEvent(f.ctx, &m)
	require.ErrorContains(t, err, "restricted")
	require.NotContains(t, err.Error(), secret)
	require.Equal(t, before, f.export())
	m.Payload = nil
	for _, c := range [][]byte{nil, make([]byte, 31), make([]byte, 33)} {
		m.Commitment = c
		_, err = f.msg.PublishEvent(f.ctx, &m)
		require.ErrorContains(t, err, "32 bytes")
	}
	m.Schema = secret + "/1"
	m.Commitment = make([]byte, 32)
	_, err = f.msg.PublishEvent(f.ctx, &m)
	require.ErrorIs(t, err, pledgeway.ErrNotAllowed)
	require.NotContains(t, err.Error(), secret)

	m.Schema, m.Commitment = schema, pledgeway.Hash([]byte("salt"+secret))
	_, err = f.msg.PublishEvent(f.ctx, &m)
	require.NoError(t, err)
	f.enqueue(testMsg("c", "succeed"))
	done := f.execute("c")
	all := f.replay(0, 0)
	require.Len(t, all, 3)
	for _, e := range all {
		require.Empty(t, e.Payload)
		require.Len(t, e.Commitment, 32)
	}
	// The result can be rebuilt from the command and checked.
	payload, err := done.ResultPayload()
	require.NoError(t, err)
	require.Equal(t, pledgeway.Hash(payload), all[2].Commitment)

	state := f.export()
	raw, err := state.Marshal()
	require.NoError(t, err)
	require.NotContains(t, string(raw)+fmt.Sprint(f.ctx.EventManager().Events()), secret)
}

func TestRetention(t *testing.T) {
	f := withTopic(t, func(s *types.Topic) { s.RetainEntries = 3 })
	params := types.DefaultParams()
	params.PrunePerBlock = 2
	_, err := f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: authority, Params: params})
	require.NoError(t, err)
	first := func() uint64 {
		require.NoError(t, f.k.EndBlocker(f.ctx))
		f.export()
		return f.topic().FirstSequence
	}

	f.enqueue(testMsg("done", "succeed"))
	f.execute("done")
	f.publish("e3")
	require.EqualValues(t, 1, first(), "within retention")
	f.enqueue(testMsg("waits", "succeed")) // sequence 4
	for i := range 6 {
		f.publish(fmt.Sprintf("more-%d", i))
	}
	// 10 entries, 3 to keep, but the pending command holds back entry 4.
	require.EqualValues(t, 3, first())
	require.EqualValues(t, 4, first())
	require.EqualValues(t, 4, first())

	// A pruned command still answers and still blocks its ID.
	require.Equal(t, succeeded, f.execute("done").State)
	require.True(t, f.enqueue(testMsg("done", "succeed")).Existing)
	_, err = f.msg.Enqueue(f.ctx, testMsg("done", "retry"))
	require.ErrorIs(t, err, pledgeway.ErrConflict)
	require.EqualValues(t, 3, f.publish("e3"), "a pruned event still answers its retry")

	f.execute("waits") // entry 11
	require.EqualValues(t, 6, first())
	require.EqualValues(t, 8, first())
	require.EqualValues(t, 9, first())
	require.EqualValues(t, 9, first())

	gap := f.entries(7, 0)
	require.Equal(t, types.QueryEntriesResponse{Cursor: 7, FirstAvailable: 9, Gap: true, Archive: "https://archive.example/acme"}, *gap)
	require.True(t, f.entries(0, 0).Gap)
	require.Len(t, f.replay(8, 0), 3, "the cursor just before the first entry misses nothing")

	// Keeping everything stops the pruning.
	f.update(func(s *types.Topic) { s.RetainEntries = 0 })
	f.publish("last")
	require.EqualValues(t, 9, first())
}

// One busy topic cannot keep the others from being pruned.
func TestPruningTakesTurns(t *testing.T) {
	f := newFixture(t)
	params := types.DefaultParams()
	params.PrunePerBlock = 2
	require.NoError(t, f.k.Params.Set(f.ctx, params))
	names := []string{"acme/a", "acme/b", "acme/c"}
	for _, id := range names {
		s := settings()
		s.Id, s.RetainEntries = id, 1
		_, err := f.msg.CreateTopic(f.ctx, &types.MsgCreateTopic{Owner: owner, Topic: s})
		require.NoError(t, err)
		for i := range 9 {
			_, err := f.msg.PublishEvent(f.ctx, &types.MsgPublishEvent{Publisher: erp, OperationId: fmt.Sprintf("%s-%d", id[5:], i), Topic: id, Schema: schema})
			require.NoError(t, err)
		}
	}
	firsts := func() (out []uint64) {
		for _, id := range names {
			topic, err := f.k.Topics.Get(f.ctx, id)
			require.NoError(t, err)
			out = append(out, topic.FirstSequence)
		}
		return out
	}
	for range 3 {
		require.NoError(t, f.k.EndBlocker(f.ctx))
	}
	require.Equal(t, []uint64{3, 3, 3}, firsts())
	for range 9 {
		require.NoError(t, f.k.EndBlocker(f.ctx))
	}
	require.Equal(t, []uint64{9, 9, 9}, firsts())
	empty, err := f.k.PruneQueue.Iterate(f.ctx, nil)
	require.NoError(t, err)
	defer empty.Close()
	require.False(t, empty.Valid())
}

func TestEntriesLimits(t *testing.T) {
	f := withTopic(t, nil)
	require.Empty(t, f.entries(0, 5).Entries)
	for i := range 105 {
		f.publish(fmt.Sprintf("e%d", i))
	}
	for limit, want := range map[uint32]int{0: 100, 7: 7, 101: 100, math.MaxUint32: 100} {
		require.Len(t, f.entries(0, limit).Entries, want)
	}
	for _, after := range []uint64{105, 106, math.MaxUint64} {
		res := f.entries(after, 0)
		require.Empty(t, res.Entries)
		require.Equal(t, after, res.Cursor)
		require.False(t, res.Gap)
	}
}

func TestQueries(t *testing.T) {
	f := withTopic(t, nil)
	for i := range 6 {
		f.enqueue(testMsg(fmt.Sprintf("c%d", 9-i), "succeed"))
	}
	f.execute("c8")
	list := func(state types.CommandState, limit uint64) (ids []string) {
		page := &query.PageRequest{Limit: limit}
		for {
			res, err := f.query.Commands(f.ctx, &types.QueryCommandsRequest{Topic: topicID, State: state, Pagination: page})
			require.NoError(t, err)
			for _, c := range res.Commands {
				ids = append(ids, c.CommandId)
			}
			if len(res.Pagination.NextKey) == 0 {
				return ids
			}
			page = &query.PageRequest{Key: res.Pagination.NextKey, Limit: limit}
		}
	}
	require.Equal(t, []string{"c9", "c7", "c6", "c5", "c4"}, list(pending, 2), "oldest first")
	require.Equal(t, []string{"c8"}, list(succeeded, 2))
	require.Equal(t, []string{"c4", "c5", "c6", "c7", "c8", "c9"}, list(0, 4))

	_, err := f.query.Command(f.ctx, &types.QueryCommandRequest{Topic: topicID, CommandId: "none"})
	require.Equal(t, codes.NotFound, status.Code(err))
	require.ErrorIs(t, err, pledgeway.ErrNotFound)
	_, err = f.query.Topic(f.ctx, &types.QueryTopicRequest{Id: "\x00"})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	_, err = f.query.Commands(f.ctx, &types.QueryCommandsRequest{Topic: topicID, State: 99})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
}

func TestUpdateParams(t *testing.T) {
	f := newFixture(t)
	_, err := f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: owner, Params: types.DefaultParams()})
	require.Error(t, err)
	for _, edit := range []func(*types.Params){
		func(p *types.Params) { p.MaxPageSize = 0 }, func(p *types.Params) { p.MaxPayloadBytes = types.MaxPayloadBytes + 1 },
	} {
		p := types.DefaultParams()
		edit(&p)
		_, err := f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: authority, Params: p})
		require.Error(t, err)
	}
}
