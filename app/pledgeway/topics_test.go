package pledgeway_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/pledgeway"
	topics "github.com/terra-money/core/v2/x/topics/types"
)

const (
	pending   = topics.CommandState_COMMAND_STATE_PENDING
	succeeded = topics.CommandState_COMMAND_STATE_SUCCEEDED
	rejected  = topics.CommandState_COMMAND_STATE_REJECTED
	cancelled = topics.CommandState_COMMAND_STATE_CANCELLED
	expired   = topics.CommandState_COMMAND_STATE_EXPIRED
)

func (r *R1) publish(operation, payload string) *topics.MsgPublishEvent {
	return &topics.MsgPublishEvent{Publisher: r.Actor("erp").String(), OperationId: operation, Topic: r.Topic, Schema: "invoice/1", Payload: []byte(payload)}
}

// count is a command for the test handler, which counts and moves no money.
func (r *R1) count(command, key, outcome string) *topics.MsgEnqueue {
	return &topics.MsgEnqueue{
		Publisher: r.Actor("erp").String(), Topic: r.Topic, CommandId: command, Handler: "topics.test", HandlerVersion: 1,
		Body: CounterBody(key, outcome), Deadline: r.In(100),
	}
}

// counted is how often the test handler ran for a key and was kept.
func (r *R1) counted(key string) uint64 {
	r.t.Helper()
	var state topics.GenesisState
	r.EncodingConfig.Marshaler.MustUnmarshalJSON(json.RawMessage(r.State("topics")["topics"]), &state)
	for _, c := range state.TestCounts {
		if c.Key == key {
			return c.Count
		}
	}
	return 0
}

func (r *R1) cancelCommand(signer, command string) *topics.MsgCancelCommand {
	return &topics.MsgCancelCommand{Signer: r.Actor(signer).String(), Topic: r.Topic, CommandId: command}
}

func (r *R1) expireCommand(command string) *topics.MsgExpireCommand {
	return &topics.MsgExpireCommand{Signer: r.Actor("stranger").String(), Topic: r.Topic, CommandId: command}
}

// TP1 and B04's normal operation.
func TestTP1_AnERPRecoversItsResult(t *testing.T) {
	eachWay(t, func(t *testing.T, r *R1, restart func()) {
		r.OK(r.publish("event-1", "invoice R1 approved"))
		r.RequireEvent("EntryCommitted", r.Topic)
		first := Must[topics.MsgEnqueueResponse](r.Chain, r.count("cmd-1", "k", "succeed"))
		require.False(t, first.Existing)
		_, before := r.readAll(0, 1)
		restart() // the ERP is gone

		r.Claim(t, "a second consumer finds the pending command", func(t *testing.T, r *R1) {
			cmd := r.Command("cmd-1")
			require.Equal(t, pending, cmd.State)
			require.Equal(t, first.Sequence, cmd.Sequence)
			require.Zero(t, cmd.Attempts)
			res, err := r.Topics().Commands(r.Ctx, &topics.QueryCommandsRequest{Topic: r.Topic, State: pending})
			require.NoError(t, err)
			require.Len(t, res.Commands, 1)
			require.Equal(t, cmd, res.Commands[0])
		})
		done := r.Execute("cmd-1")
		r.RequireEvent("CommandResolved", "cmd-1")
		require.Equal(t, succeeded, done.State, "%s %v", done.Reason, done.LastAttempt)
		restart()

		r.Claim(t, "the ERP reconnects and recovers the outcome by ID", func(t *testing.T, r *R1) {
			again := Must[topics.MsgEnqueueResponse](r.Chain, r.redo("cmd-1"))
			require.True(t, again.Existing)
			require.Equal(t, first.Sequence, again.Sequence)
			require.Equal(t, done, r.Command("cmd-1"))
			require.Equal(t, done.ResolvedHeight, done.ResolvedHeight)
		})
		r.Claim(t, "redelivery does not run the handler twice", func(t *testing.T, r *R1) {
			require.EqualValues(t, 1, r.counted("k"))
			require.Equal(t, done, r.Execute("cmd-1"))
			require.EqualValues(t, 1, r.counted("k"))
		})
		r.Claim(t, "both consumers see the same ordered outcome", func(t *testing.T, r *R1) {
			whole, end := r.readAll(0, 2)
			require.Len(t, whole, 3)
			require.Equal(t, []topics.EntryKind{1, 2, 3}, []topics.EntryKind{whole[0].Kind, whole[1].Kind, whole[2].Kind}, "event, command, result")
			require.Equal(t, "invoice R1 approved", string(whole[0].Payload))
			require.Equal(t, sum(whole[0].Payload), whole[0].Commitment)
			require.Equal(t, r.Actor("erp").String(), whole[0].Publisher)
			require.Equal(t, "cmd-1", whole[1].CommandId)
			require.Equal(t, "cmd-1", whole[2].CommandId)
			require.Equal(t, done.ResultSequence, whole[2].Sequence)
			resumed, end2 := r.readAll(before, 100)
			require.Equal(t, whole[before:], resumed)
			require.Equal(t, end, end2)
		})
		r.Claim(t, "a conflicting ID fails", func(t *testing.T, r *R1) {
			r.Fails(r.count("cmd-1", "other", "succeed"), pledgeway.ErrConflict)
			m := r.redo("cmd-1")
			m.Deadline.Height++
			r.Fails(m, pledgeway.ErrConflict)
			m = r.redo("cmd-1")
			m.Handler = "intents.fill"
			r.Fails(m, nil)
			require.Equal(t, done, r.Command("cmd-1"))
		})
		r.Claim(t, "an exact event retry is one entry", func(t *testing.T, r *R1) {
			n := len(first2(r.readAll(0, 100)))
			res := Must[topics.MsgPublishEventResponse](r.Chain, r.publish("event-1", "invoice R1 approved"))
			require.EqualValues(t, 1, res.Sequence)
			r.Fails(r.publish("event-1", "something else"), pledgeway.ErrConflict)
			require.Len(t, first2(r.readAll(0, 100)), n)
		})
	})
}

func first2(entries []topics.Entry, _ uint64) []topics.Entry { return entries }

// redo is the message that enqueued a command, built again from its record.
func (r *R1) redo(command string) *topics.MsgEnqueue {
	r.t.Helper()
	c := r.Command(command)
	return &topics.MsgEnqueue{
		Publisher: c.Publisher, Topic: c.Topic, CommandId: c.CommandId, Handler: c.Handler,
		HandlerVersion: c.HandlerVersion, Body: c.Body, Deadline: c.Deadline,
	}
}

func TestTP1_OnlyThePolicyPublishesAndExecutes(t *testing.T) {
	eachWay(t, func(t *testing.T, r *R1, restart func()) {
		r.OK(r.count("cmd-1", "k", "succeed"))
		restart()
		r.Claim(t, "an unauthorized execution fails", func(t *testing.T, r *R1) {
			for _, who := range []string{"mallory", "erp", "operator"} {
				r.Fails(r.ExecuteMsg(who, "cmd-1"), pledgeway.ErrUnauthorized, who)
			}
			require.Equal(t, pending, r.Command("cmd-1").State)
			require.Zero(t, r.counted("k"))
		})
		r.Claim(t, "only publishers publish and enqueue", func(t *testing.T, r *R1) {
			event := r.publish("e", "x")
			event.Publisher = r.Actor("mallory").String()
			r.Fails(event, pledgeway.ErrUnauthorized)
			m := r.count("cmd-2", "k", "succeed")
			m.Publisher = r.Actor("worker").String()
			r.Fails(m, pledgeway.ErrUnauthorized)
		})
		r.Claim(t, "only the namespace owner opens a topic and only its owner changes it", func(t *testing.T, r *R1) {
			s := r.TopicSettings()
			s.Id = "trade/other"
			r.Fails(&topics.MsgCreateTopic{Owner: r.Actor("mallory").String(), Topic: s}, pledgeway.ErrUnauthorized)
			r.Fails(&topics.MsgCreateTopic{Owner: r.Actor("operator").String(), Topic: r.TopicSettings()}, nil, "a topic was created twice")
			s = r.TopicSettings()
			s.Executors = []string{r.Actor("mallory").String()}
			r.Fails(&topics.MsgUpdateTopic{Owner: r.Actor("mallory").String(), Topic: s}, pledgeway.ErrUnauthorized)
		})
		r.Claim(t, "unlisted schemas and handlers are refused", func(t *testing.T, r *R1) {
			e := r.publish("e2", "x")
			e.Schema = "invoice/2"
			r.Fails(e, nil)
			m := r.count("cmd-3", "k", "succeed")
			m.Handler = "obligations.fund"
			r.Fails(m, nil)
			m = r.count("cmd-3", "k", "succeed")
			m.HandlerVersion = 99
			r.Fails(m, nil)
			r.Fails(r.count("cmd-3", "k", "explode"), nil, "a body the handler cannot read was queued")
		})
		r.Claim(t, "a denied executor is refused although it is listed", func(t *testing.T, r *R1) {
			s := r.TopicSettings()
			s.Denied = []string{r.Actor("worker").String()}
			before := r.policyVersion()
			res := Must[topics.MsgUpdateTopicResponse](r.Chain, &topics.MsgUpdateTopic{Owner: r.Actor("operator").String(), Topic: s})
			require.Greater(t, res.PolicyVersion, before)
			require.Equal(t, res.PolicyVersion, r.policyVersion())
			r.Fails(r.ExecuteMsg("worker", "cmd-1"), pledgeway.ErrUnauthorized)
			require.Zero(t, r.counted("k"))
			cmd := Must[topics.MsgExecuteResponse](r.Chain, r.ExecuteMsg("worker2", "cmd-1")).Command
			require.Equal(t, succeeded, cmd.State)
			// Knowing the result is not executing, but the denied account may
			// be refused even that.
			if res, err := Try[topics.MsgExecuteResponse](r.Chain, r.ExecuteMsg("worker", "cmd-1")); err == nil {
				require.Equal(t, cmd, res.Command)
			}
			require.EqualValues(t, 1, r.counted("k"))
		})
	})
}

func (r *R1) policyVersion() uint64 {
	r.t.Helper()
	res, err := r.Topics().Topic(r.Ctx, &topics.QueryTopicRequest{Id: r.Topic})
	require.NoError(r.t, err)
	return res.Topic.PolicyVersion
}

// B04's failure and recovery.
func TestTP1_EveryWayACommandEnds(t *testing.T) {
	eachWay(t, func(t *testing.T, r *R1, restart func()) {
		r.OK(r.count("retry", "retry", "retry"))
		r.OK(r.count("reject", "reject", "reject"))
		r.OK(r.count("cancel", "cancel", "succeed"))
		late := r.count("late", "late", "succeed")
		late.Deadline = r.In(40)
		r.OK(late)
		restart()

		r.Claim(t, "a retryable failure leaves it pending with its reason", func(t *testing.T, r *R1) {
			for n := uint32(1); n <= 3; n++ {
				cmd := r.Execute("retry")
				require.Equal(t, pending, cmd.State)
				require.Equal(t, n, cmd.Attempts)
				require.NotEmpty(t, cmd.LastAttempt.Reason)
				require.Equal(t, r.Height(), cmd.LastAttempt.Height)
				require.Zero(t, cmd.ResultSequence)
			}
			require.Zero(t, r.counted("retry"), "writes of a failed attempt were kept")
			// It is not stuck: its publisher can end it.
			r.OK(r.cancelCommand("erp", "retry"))
			require.Equal(t, cancelled, r.Command("retry").State)
		})
		r.Claim(t, "a rejection is final and leaves only its reason", func(t *testing.T, r *R1) {
			cmd := r.Execute("reject")
			require.Equal(t, rejected, cmd.State)
			require.NotEmpty(t, cmd.Reason)
			require.Empty(t, cmd.Effects)
			require.Zero(t, r.counted("reject"))
			require.Equal(t, cmd, r.Execute("reject"))
		})
		r.Claim(t, "a cancelled command never runs", func(t *testing.T, r *R1) {
			r.Fails(r.cancelCommand("mallory", "cancel"), pledgeway.ErrUnauthorized)
			r.Fails(r.cancelCommand("worker", "cancel"), pledgeway.ErrUnauthorized)
			r.OK(r.cancelCommand("operator", "cancel"))
			r.RequireEvent("CommandResolved", "cancel")
			_, _ = r.Tx(r.ExecuteMsg("worker", "cancel"))
			require.Equal(t, cancelled, r.Command("cancel").State)
			require.Zero(t, r.counted("cancel"))
			require.NotZero(t, r.Command("cancel").ResultSequence)
		})
		r.Claim(t, "an expired command never runs", func(t *testing.T, r *R1) {
			r.Fails(r.expireCommand("late"), nil, "it was expired early")
			r.ToHeight(late.Deadline.Height - 1)
			if !r.live { // in a live chain the next transaction is at the deadline
				r.Fails(r.expireCommand("late"), nil, "it was expired one block early")
				r.NextBlock(1)
			}
			_, _ = r.Tx(r.ExecuteMsg("worker", "late"))
			require.Zero(t, r.counted("late"), "it ran at its deadline")
			require.NotEqual(t, succeeded, r.Command("late").State)
			if r.Command("late").State == pending {
				r.OK(r.expireCommand("late"))
			}
			require.Equal(t, expired, r.Command("late").State)
		})
		restart()
		r.Claim(t, "every end has one result entry", func(t *testing.T, r *R1) {
			entries, _ := r.readAll(0, 3)
			results := map[string]uint64{}
			for _, e := range entries {
				if e.Kind == topics.EntryKind_ENTRY_KIND_RESULT {
					require.Zero(t, results[e.CommandId], "%s has two results", e.CommandId)
					results[e.CommandId] = e.Sequence
				}
			}
			require.Len(t, results, 4)
			for id, sequence := range results {
				require.Equal(t, sequence, r.Command(id).ResultSequence, id)
			}
		})
		r.Claim(t, "an ended command cannot be cancelled or expired into another end", func(t *testing.T, r *R1) {
			_, _ = r.Tx(r.cancelCommand("erp", "reject"))
			_, _ = r.Tx(r.expireCommand("cancel"))
			require.Equal(t, rejected, r.Command("reject").State)
			require.Equal(t, cancelled, r.Command("cancel").State)
		})
	})
}

func TestTP1_TheLastBlockBeforeTheDeadlineStillRuns(t *testing.T) {
	r := NewR1(New(t))
	for name, deadline := range map[string]pledgeway.Deadline{"height": r.In(2), "time": {UnixTime: r.Unix() + 10}} {
		r.ForkR1(t, name, func(t *testing.T, r *R1) {
			m := r.count("cmd", "k", "succeed")
			m.Deadline = deadline
			r.OK(m)
			r.NextBlock(1)
			require.Equal(t, succeeded, r.Execute("cmd").State)
		})
		r.ForkR1(t, name+" reached", func(t *testing.T, r *R1) {
			m := r.count("cmd", "k", "succeed")
			m.Deadline = deadline
			r.OK(m)
			r.NextBlock(2)
			_, _ = r.Tx(r.ExecuteMsg("worker", "cmd"))
			require.Zero(t, r.counted("k"))
			late := r.count("cmd-late", "k", "succeed")
			late.Deadline = deadline
			r.Fails(late, nil, "a command past its deadline was queued")
		})
	}
}

// The first and third acceptance bullets, TP2 and B05's normal operation.
func TestTP2_RedeliveryFindsOneTransfer(t *testing.T) {
	eachWay(t, func(t *testing.T, r *R1, restart func()) {
		r.OK(r.publish("event-1", "invoice R1 approved"))
		_, cursor := r.readAll(0, 10) // both consumers stop here
		r.SubmitFunding("n1")
		r.Enqueue("pay", "fill")
		done := r.Execute("pay")
		require.Equal(t, succeeded, done.State, "%s %v", done.Reason, done.LastAttempt)
		restart() // before anyone sees the result

		r.Claim(t, "the effect reference names the payment", func(t *testing.T, r *R1) {
			require.NotEmpty(t, done.Effects)
			for _, e := range done.Effects {
				require.NotEmpty(t, e.Module)
				require.NotEmpty(t, e.Kind)
				require.NotEmpty(t, e.Id)
				require.Equal(t, done.ResolvedHeight, e.Height)
				require.NotEmpty(t, e.TxHash)
			}
			require.Equal(t, done.Effects, r.GetIntent().Fills[0].Effects)
			require.Contains(t, done.Effects, *r.GetObligation(r.Obligation).Funding, "the obligation names the same effect")
		})
		r.Claim(t, "two consumers agree from the old cursor", func(t *testing.T, r *R1) {
			one, _ := r.readAll(cursor, 1)
			two, _ := r.readAll(cursor, 100)
			require.Equal(t, one, two)
			require.Len(t, one, 2)
			require.Equal(t, topics.EntryKind_ENTRY_KIND_COMMAND, one[0].Kind)
			require.Equal(t, topics.EntryKind_ENTRY_KIND_RESULT, one[1].Kind)
			require.Equal(t, done, r.Command("pay"))
		})
		r.Claim(t, "a retry gets the original effect", func(t *testing.T, r *R1) {
			require.Equal(t, done, r.Execute("pay"))
			require.Equal(t, done, Must[topics.MsgExecuteResponse](r.Chain, r.ExecuteMsg("worker2", "pay")).Command)
			res := Must[topics.MsgEnqueueResponse](r.Chain, r.redo("pay"))
			require.True(t, res.Existing)
			require.Equal(t, done, r.Command("pay"))
			r.RequirePaidOnce()
		})
	})
}

// The second acceptance bullet.
func TestTP2_ARevokedExecutorMovesNothing(t *testing.T) {
	eachWay(t, func(t *testing.T, r *R1, restart func()) {
		r.SubmitFunding("n1")
		r.Enqueue("pay", "fill")
		m := r.redo("pay")
		m.Body = FillBody(r.Intent, "fill", Advance-1)
		r.Fails(m, pledgeway.ErrConflict, "the command ID was used with other work")
		s := r.TopicSettings()
		s.Executors = []string{r.Actor("worker2").String()}
		r.OK(&topics.MsgUpdateTopic{Owner: r.Actor("operator").String(), Topic: s})
		restart()
		before := r.State(moneyAndRecords[1:]...)
		r.Fails(r.ExecuteMsg("worker", "pay"), pledgeway.ErrUnauthorized)
		require.Equal(t, before, r.State(moneyAndRecords[1:]...))
		r.RequireUnpaid()
		require.Equal(t, pending, r.Command("pay").State)
		require.Equal(t, succeeded, Must[topics.MsgExecuteResponse](r.Chain, r.ExecuteMsg("worker2", "pay")).Command.State)
		r.RequirePaidOnce()
	})
}

const secret = "the private invoice: 100 pallets for Example GmbH"

// TP3's on-chain part and the end of the third acceptance bullet.
func TestTP3_ARestrictedTopicHoldsNoPrivatePayload(t *testing.T) {
	eachWay(t, func(t *testing.T, r *R1, restart func()) {
		s := r.TopicSettings()
		s.Id, s.Visibility, s.Readers = "trade/private", topics.Visibility_VISIBILITY_RESTRICTED, []string{r.Actor("supplier").String()}
		r.OK(&topics.MsgCreateTopic{Owner: r.Actor("operator").String(), Topic: s})
		r.Topic = s.Id
		salt := sum([]byte("a random salt"))
		commitment := sum(append(salt, secret...))
		event := func(operation string, payload, commitment []byte) *topics.MsgPublishEvent {
			m := r.publish(operation, "")
			m.Payload, m.Commitment = payload, commitment
			return m
		}
		r.Claim(t, "a payload or a missing commitment is refused", func(t *testing.T, r *R1) {
			r.Fails(event("p1", []byte(secret), nil), nil)
			r.Fails(event("p2", []byte(secret), commitment), nil)
			r.Fails(event("p3", nil, nil), nil)
			r.Fails(event("p4", nil, commitment[:31]), nil)
		})
		r.OK(event("ok", nil, commitment))
		for _, e := range r.Events {
			for _, a := range e.Attributes {
				require.NotContains(t, a.Value, secret)
			}
		}
		restart()

		r.Claim(t, "the entry holds only the commitment and the metadata", func(t *testing.T, r *R1) {
			entries, _ := r.readAll(0, 10)
			require.Len(t, entries, 1)
			require.Empty(t, entries[0].Payload)
			require.Equal(t, commitment, entries[0].Commitment)
			// What stays observable, on purpose.
			require.Equal(t, r.Actor("erp").String(), entries[0].Publisher)
			require.Equal(t, "invoice/1", entries[0].Schema)
			require.NotZero(t, entries[0].Height)
			require.NotZero(t, entries[0].UnixTime)
			require.NotContains(t, r.State("topics")["topics"], secret)
		})
		r.Claim(t, "a command's body is public and its entry says so only by hash", func(t *testing.T, r *R1) {
			r.OK(r.count("cmd", "k", "succeed"))
			require.Equal(t, succeeded, r.Execute("cmd").State)
			entries, _ := r.readAll(1, 10)
			require.Len(t, entries, 2)
			require.Empty(t, entries[0].Payload)
			require.Empty(t, entries[1].Payload)
			require.Equal(t, sum(CounterBody("k", "succeed")), entries[0].Commitment)
			require.Equal(t, CounterBody("k", "succeed"), r.Command("cmd").Body)
		})
		r.Claim(t, "it cannot be made public", func(t *testing.T, r *R1) {
			open := s
			open.Visibility = topics.Visibility_VISIBILITY_PUBLIC
			_, _ = r.Tx(&topics.MsgUpdateTopic{Owner: r.Actor("operator").String(), Topic: open})
			res, err := r.Topics().Topic(r.Ctx, &topics.QueryTopicRequest{Id: s.Id})
			require.NoError(t, err)
			require.Equal(t, topics.Visibility_VISIBILITY_RESTRICTED, res.Topic.Visibility)
		})
		r.Claim(t, "a revoked reader is off the committed list", func(t *testing.T, r *R1) {
			fewer := s
			fewer.Readers = nil
			r.OK(&topics.MsgUpdateTopic{Owner: r.Actor("operator").String(), Topic: fewer})
			res, err := r.Topics().Topic(r.Ctx, &topics.QueryTopicRequest{Id: s.Id})
			require.NoError(t, err)
			require.Empty(t, res.Topic.Readers)
		})
	})
}

func TestTP3_AnExpiredCursorGetsAGap(t *testing.T) {
	eachWay(t, func(t *testing.T, r *R1, restart func()) {
		s := r.TopicSettings()
		s.RetainEntries = 4
		r.OK(&topics.MsgUpdateTopic{Owner: r.Actor("operator").String(), Topic: s})
		r.OK(r.count("old", "k", "succeed"))
		old := r.redo("old")
		require.Equal(t, succeeded, r.Execute("old").State)
		for i := range 10 {
			r.OK(r.publish(fmt.Sprintf("event-%d", i), fmt.Sprintf("payload %d", i)))
		}
		r.NextBlock(5)
		restart()

		r.Claim(t, "the gap is explicit and names the archive", func(t *testing.T, r *R1) {
			page := r.entries(0, 100)
			require.True(t, page.Gap)
			require.Empty(t, page.Entries)
			require.Zero(t, page.Cursor)
			require.EqualValues(t, 9, page.FirstAvailable, "12 entries, the latest 4 kept")
			require.Equal(t, s.Archive, page.Archive)
			require.True(t, r.entries(7, 100).Gap)
		})
		r.Claim(t, "reading on from the first kept entry is whole", func(t *testing.T, r *R1) {
			entries, end := r.readAll(8, 3)
			require.Len(t, entries, 4)
			require.EqualValues(t, 12, end)
			require.Equal(t, "payload 9", string(entries[3].Payload))
		})
		r.Claim(t, "pruned work cannot be done again", func(t *testing.T, r *R1) {
			res := Must[topics.MsgEnqueueResponse](r.Chain, old)
			require.True(t, res.Existing)
			require.EqualValues(t, 1, res.Sequence)
			require.Equal(t, succeeded, r.Execute("old").State)
			require.EqualValues(t, 1, r.counted("k"))
			event := Must[topics.MsgPublishEventResponse](r.Chain, r.publish("event-0", "payload 0"))
			require.EqualValues(t, 3, event.Sequence)
			r.Fails(r.publish("event-0", "changed"), pledgeway.ErrConflict)
			_, end := r.readAll(8, 100)
			require.EqualValues(t, 12, end)
		})
	})
}

func TestTP1_SizeAndPageLimits(t *testing.T) {
	r := NewR1(New(t))
	res, err := r.Topics().Params(r.Ctx, &topics.QueryParamsRequest{})
	require.NoError(t, err)
	p := res.Params
	require.NotZero(t, p.MaxPayloadBytes)
	r.Fails(r.publish("big", strings.Repeat("x", int(p.MaxPayloadBytes)+1)), nil)
	r.OK(r.publish("fits", strings.Repeat("x", int(p.MaxPayloadBytes))))
	r.Fails(r.publish(strings.Repeat("i", 65), "x"), nil, "an operation ID over 64 characters")
	r.Fails(r.count(strings.Repeat("c", int(p.MaxIdLength)+1), "k", "succeed"), nil)
	for i := range int(p.MaxPageSize) + 1 {
		r.OK(r.publish(fmt.Sprint("n", i), "x"))
	}
	page, err := r.Topics().Entries(r.Ctx, &topics.QueryEntriesRequest{Topic: r.Topic, Limit: p.MaxPageSize + 1})
	if err == nil {
		require.LessOrEqual(t, len(page.Entries), int(p.MaxPageSize))
	}
	require.Len(t, r.entries(0, 0).Entries, int(p.MaxPageSize))
}
