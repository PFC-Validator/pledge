package keeper_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	errorsmod "cosmossdk.io/errors"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	"github.com/terra-money/core/v2/x/topics/types"
)

const (
	pending   = types.CommandState_COMMAND_STATE_PENDING
	succeeded = types.CommandState_COMMAND_STATE_SUCCEEDED
	rejected  = types.CommandState_COMMAND_STATE_REJECTED
	cancelled = types.CommandState_COMMAND_STATE_CANCELLED
	expired   = types.CommandState_COMMAND_STATE_EXPIRED
)

// TP1: the ERP disconnects after enqueue and recovers the outcome by ID.
func TestRecoverResultByID(t *testing.T) {
	f := withTopic(t, nil)
	require.EqualValues(t, 1, f.publish("fact"))
	first := f.enqueue(testMsg("pay-1", "succeed"))
	require.Equal(t, types.MsgEnqueueResponse{Sequence: 2}, *first)
	require.Zero(t, f.count("r1"), "queueing runs nothing")

	f.ctx = f.ctx.WithBlockHeight(11).WithTxBytes([]byte("execute"))
	done := f.execute("pay-1")
	require.Equal(t, succeeded, done.State)
	require.EqualValues(t, 3, done.ResultSequence)
	require.Equal(t, []pledgeway.EffectRef{pledgeway.NewEffect(f.ctx, "topics", "test_count", "r1/1")}, done.Effects)

	f.ctx = f.ctx.WithBlockHeight(12).WithTxBytes([]byte("again"))
	require.Equal(t, done, f.execute("pay-1"), "redelivery returns the original result")
	require.EqualValues(t, 1, f.count("r1"), "the handler ran once")
	require.Equal(t, types.MsgEnqueueResponse{Sequence: 2, Existing: true}, *f.enqueue(testMsg("pay-1", "succeed")))

	// Two consumers with different cursors and page sizes agree.
	all := f.replay(0, 1)
	require.Len(t, all, 3)
	require.Equal(t, all, f.replay(0, 100))
	require.Equal(t, all[1:], f.replay(1, 2))
	require.Equal(t, types.EntryKind_ENTRY_KIND_COMMAND, all[1].Kind)
	require.Equal(t, types.EntryKind_ENTRY_KIND_RESULT, all[2].Kind)
	var result types.Command
	require.NoError(t, result.Unmarshal(all[2].Payload))
	result.Body = done.Body
	require.Equal(t, done, result, "the log alone tells the outcome")
	f.export()
}

func TestCommandIDConflicts(t *testing.T) {
	f := withTopic(t, func(s *types.Topic) { s.Publishers = append(s.Publishers, stranger) })
	f.enqueue(testMsg("pay-1", "succeed"))
	for name, edit := range map[string]func(*types.MsgEnqueue){
		"body":      func(m *types.MsgEnqueue) { m.Body = testBody("r2", "succeed") },
		"publisher": func(m *types.MsgEnqueue) { m.Publisher = stranger },
		"deadline":  func(m *types.MsgEnqueue) { m.Deadline = deadline(99, 0) },
		"handler":   func(m *types.MsgEnqueue) { m.Handler, m.HandlerVersion = funcName, 2 },
	} {
		for _, state := range []string{"pending", "finished"} {
			m := testMsg("pay-1", "succeed")
			edit(m)
			_, err := f.msg.Enqueue(f.ctx, m)
			require.ErrorIs(t, err, pledgeway.ErrConflict, "%s while %s", name, state)
			f.execute("pay-1")
		}
	}
	require.EqualValues(t, 1, f.count("r1"))
	require.Zero(t, f.count("r2"))
}

// An exact retry only asks what happened, so later changes cannot break it.
func TestEnqueueRetryAfterRulesChange(t *testing.T) {
	f := withTopic(t, nil)
	m := testMsg("pay-1", "succeed")
	m.Deadline = deadline(20, 0)
	f.enqueue(m)
	f.update(func(s *types.Topic) { s.Denied, s.Handlers = []string{erp}, nil })
	f.ctx = f.ctx.WithBlockHeight(50)
	require.True(t, f.enqueue(m).Existing)
}

func TestEnqueueRefusals(t *testing.T) {
	f := withTopic(t, func(s *types.Topic) { s.Denied = []string{stranger}; s.Publishers = append(s.Publishers, stranger) })
	before := f.export()
	for name, c := range map[string]struct {
		edit func(*types.MsgEnqueue)
		want error
	}{
		"not a publisher":      {func(m *types.MsgEnqueue) { m.Publisher = worker }, pledgeway.ErrUnauthorized},
		"denied wins":          {func(m *types.MsgEnqueue) { m.Publisher = stranger }, pledgeway.ErrUnauthorized},
		"unknown topic":        {func(m *types.MsgEnqueue) { m.Topic = "acme/none" }, pledgeway.ErrNotFound},
		"unknown version":      {func(m *types.MsgEnqueue) { m.HandlerVersion = 2 }, pledgeway.ErrNotAllowed},
		"unlisted handler":     {func(m *types.MsgEnqueue) { m.Handler = "other" }, pledgeway.ErrNotAllowed},
		"refused by handler":   {func(m *types.MsgEnqueue) { m.Body = testBody("r1", "explode") }, nil},
		"not canonical":        {func(m *types.MsgEnqueue) { m.Body = append(m.Body, 0x18, 0x01) }, nil},
		"long body":            {func(m *types.MsgEnqueue) { m.Body = make([]byte, 16_385) }, pledgeway.ErrLimit},
		"deadline is now":      {func(m *types.MsgEnqueue) { m.Deadline = deadline(10, 0) }, pledgeway.ErrExpired},
		"deadline time past":   {func(m *types.MsgEnqueue) { m.Deadline = deadline(0, 1_000) }, pledgeway.ErrExpired},
		"negative deadline":    {func(m *types.MsgEnqueue) { m.Deadline = deadline(-1, 0) }, nil},
		"bad ID":               {func(m *types.MsgEnqueue) { m.CommandId = "a/b" }, nil},
		"long ID":              {func(m *types.MsgEnqueue) { m.CommandId = strings.Repeat("a", 65) }, nil},
		"publisher not bech32": {func(m *types.MsgEnqueue) { m.Publisher = strings.ToUpper(erp) }, nil},
	} {
		m := testMsg("pay-1", "succeed")
		c.edit(m)
		_, err := f.msg.Enqueue(f.ctx, m)
		require.Error(t, err, name)
		if c.want != nil {
			require.ErrorIs(t, err, c.want, name)
		}
	}
	require.Equal(t, before, f.export())
}

// The executor's rights are those of the moment of execution.
func TestExecutorRevokedAfterEnqueue(t *testing.T) {
	f := withTopic(t, nil)
	f.enqueue(testMsg("pay-1", "succeed"))
	f.update(func(s *types.Topic) { s.Denied = []string{worker} })
	before := f.export()
	for _, who := range []string{worker, erp, owner, stranger, ""} {
		_, err := f.msg.Execute(f.ctx, &types.MsgExecute{Executor: who, Topic: topicID, CommandId: "pay-1"})
		require.ErrorIs(t, err, pledgeway.ErrUnauthorized)
	}
	require.Equal(t, before, f.export())

	f.update(func(s *types.Topic) { s.Denied = nil })
	require.Equal(t, succeeded, f.execute("pay-1").State)
}

func TestRejectAndRetryDiscardWrites(t *testing.T) {
	f := withTopic(t, nil)
	f.enqueue(testMsg("no", "reject"))
	f.enqueue(testMsg("later", "retry"))

	no := f.execute("no")
	require.Equal(t, rejected, no.State)
	require.Equal(t, "pledgeway/4: not possible in the current state", no.Reason)
	require.EqualValues(t, 3, no.ResultSequence)
	require.Empty(t, no.Effects)

	for i := uint32(1); i <= 3; i++ {
		f.ctx = f.ctx.WithBlockHeight(f.ctx.BlockHeight() + 1)
		later := f.execute("later")
		require.Equal(t, pending, later.State)
		require.Equal(t, i, later.Attempts)
		require.Equal(t, &types.Attempt{Executor: worker, Height: f.ctx.BlockHeight(), Reason: "pledgeway/7: held by policy"}, later.LastAttempt)
	}
	require.Zero(t, f.count("r1"))
	require.Len(t, f.replay(0, 0), 3, "a try that leaves the command pending adds no entry")
	require.Len(t, f.events(types.EventCommandDeferred), 3)
	require.Equal(t, no, f.execute("no"))
	f.export()
}

func TestRetrySucceedsOnce(t *testing.T) {
	f := withTopic(t, nil)
	ready := false
	f.queueFunc("pay-1", func(ctx sdk.Context, req expected.CommandRequest) ([]pledgeway.EffectRef, error) {
		require.Equal(t, expected.CommandRequest{Topic: topicID, CommandID: "pay-1", Publisher: erp, Executor: worker, Version: 2, Body: []byte("body")}, req)
		require.NoError(t, f.k.TestCounts.Set(ctx, "paid", 1))
		ctx.EventManager().EmitEvent(sdk.NewEvent("paid"))
		if !ready {
			return nil, errors.New("bank says no")
		}
		return []pledgeway.EffectRef{{Module: "bank", Id: "1"}}, nil
	})
	require.Equal(t, "unregistered error", f.execute("pay-1").LastAttempt.Reason)
	require.Zero(t, f.count("paid"))
	require.Empty(t, f.events("paid"), "events of a discarded try are discarded")

	ready = true
	require.Equal(t, succeeded, f.execute("pay-1").State)
	f.execute("pay-1")
	require.Equal(t, 2, f.handler.calls)
	require.EqualValues(t, 1, f.count("paid"))
	require.Len(t, f.events("paid"), 1)
	resolved := f.events(types.EventCommandResolved)
	require.Len(t, resolved, 1)
	require.Equal(t, "pay-1", attribute(resolved[0], "operation_id"))
	require.Equal(t, "1", attribute(resolved[0], "version"))
}

// A reason is consensus state, so it holds nothing two nodes could differ on.
func TestReasonIsDeterministicAndBounded(t *testing.T) {
	long := errorsmod.Register("topics_test", 2, strings.Repeat("x", 1_000))
	for name, c := range map[string]struct {
		err  error
		want string
	}{
		"pointer":  {errorsmod.Wrapf(pledgeway.ErrHeld, "at %p", new(int)), "pledgeway/7: held by policy"},
		"terminal": {fmt.Errorf("outer: %w", pledgeway.Terminal(errorsmod.Wrap(pledgeway.ErrEvidence, "secret"))), "pledgeway/11: the attestation cannot be relied on"},
		"long":     {long, "topics_test/2: " + strings.Repeat("x", types.MaxReasonBytes-len("topics_test/2: "))},
		"no code":  {fmt.Errorf("at %p", new(int)), "unregistered error"},
	} {
		f := withTopic(t, nil)
		f.queueFunc("c", func(sdk.Context, expected.CommandRequest) ([]pledgeway.EffectRef, error) { return nil, c.err })
		got := f.execute("c")
		if got.State == pending {
			got.Reason = got.LastAttempt.Reason
		}
		require.Equal(t, c.want, got.Reason, name)
		f.export()
	}
}

func TestDeadlineReached(t *testing.T) {
	for name, c := range map[string]struct {
		limit  pledgeway.Deadline
		height int64
		unix   int64
		want   types.CommandState
	}{
		"before height":    {deadline(20, 0), 19, 9_999, succeeded},
		"at height":        {deadline(20, 0), 20, 1_000, expired},
		"before time":      {deadline(0, 2_000), 9_999, 1_999, succeeded},
		"at time":          {deadline(0, 2_000), 11, 2_000, expired},
		"either is enough": {deadline(20, 2_000), 11, 2_000, expired},
	} {
		f := withTopic(t, nil)
		m := testMsg("c", "succeed")
		m.Deadline = c.limit
		f.enqueue(m)
		f.ctx = f.ctx.WithBlockHeight(c.height).WithBlockTime(time.Unix(c.unix, 0))
		got := f.execute("c")
		require.Equal(t, c.want, got.State, name)
		require.EqualValues(t, 2, got.ResultSequence, name)
		if c.want == expired {
			require.Zero(t, f.count("r1"), name)
			require.Equal(t, got, f.execute("c"), name)
		}
		f.export()
	}
}

func TestCancelAndExpire(t *testing.T) {
	f := withTopic(t, nil)
	for _, id := range []string{"by-publisher", "by-owner", "ends", "done"} {
		m := testMsg(id, "succeed")
		if id == "ends" {
			m.Deadline = deadline(20, 0)
		}
		f.enqueue(m)
	}
	f.execute("done")
	cancel := func(who, id string) error {
		_, err := f.msg.CancelCommand(f.ctx, &types.MsgCancelCommand{Signer: who, Topic: topicID, CommandId: id})
		return err
	}
	expire := func(id string) error {
		_, err := f.msg.ExpireCommand(f.ctx, &types.MsgExpireCommand{Signer: stranger, Topic: topicID, CommandId: id})
		return err
	}
	require.ErrorIs(t, cancel(worker, "by-publisher"), pledgeway.ErrUnauthorized)
	require.ErrorIs(t, cancel(erp, "done"), pledgeway.ErrState)
	require.ErrorIs(t, expire("done"), pledgeway.ErrState)
	require.ErrorIs(t, expire("by-owner"), pledgeway.ErrState, "it has no deadline")
	require.ErrorIs(t, expire("ends"), pledgeway.ErrState, "its deadline is not reached")

	require.NoError(t, cancel(erp, "by-publisher"))
	require.NoError(t, cancel(owner, "by-owner"))
	f.ctx = f.ctx.WithBlockHeight(20)
	require.NoError(t, expire("ends"))
	require.ErrorIs(t, cancel(erp, "ends"), pledgeway.ErrState)
	require.ErrorIs(t, expire("ends"), pledgeway.ErrState)

	require.Equal(t, cancelled, f.execute("by-publisher").State, "executing it later runs nothing")
	require.Equal(t, cancelled, f.command("by-owner").State)
	require.Equal(t, expired, f.command("ends").State)
	require.EqualValues(t, 1, f.count("r1"))
	require.Len(t, f.replay(0, 3), 8)
	f.export()
}

func TestHandlerPanicIsRetryable(t *testing.T) {
	f := withTopic(t, nil)
	f.queueFunc("c", func(ctx sdk.Context, _ expected.CommandRequest) ([]pledgeway.EffectRef, error) {
		require.NoError(t, f.k.TestCounts.Set(ctx, "paid", 1))
		panic(fmt.Sprintf("at %p", f))
	})
	got := f.execute("c")
	require.Equal(t, pending, got.State)
	require.Equal(t, "topics/2: the handler panicked", got.LastAttempt.Reason)
	require.Zero(t, f.count("paid"))
}

func TestOutOfGasEndsTheTransaction(t *testing.T) {
	f := withTopic(t, nil)
	run := func(id string, meter storetypes.GasMeter, do func(sdk.Context)) {
		f.queueFunc(id, func(ctx sdk.Context, _ expected.CommandRequest) ([]pledgeway.EffectRef, error) {
			do(ctx)
			return nil, nil
		})
		before := f.export()
		defer func() {
			require.IsType(t, storetypes.ErrorOutOfGas{}, recover())
			require.Equal(t, before, f.export())
		}()
		_, _ = f.msg.Execute(f.ctx.WithGasMeter(meter), &types.MsgExecute{Executor: worker, Topic: topicID, CommandId: id})
	}
	run("transaction", storetypes.NewGasMeter(200_000), func(ctx sdk.Context) { ctx.GasMeter().ConsumeGas(1_000_000, "work") })
	// Also when the meter that ran out was a smaller one inside the handler.
	run("inner", storetypes.NewInfiniteGasMeter(), func(sdk.Context) { storetypes.NewGasMeter(1).ConsumeGas(2, "work") })
}

func TestDiscardedWorkIsPaidFor(t *testing.T) {
	f := withTopic(t, nil)
	for name, end := range map[string]func() error{
		"retry": func() error { return pledgeway.ErrHeld }, "reject": func() error { return pledgeway.Terminal(pledgeway.ErrState) }, "panic": func() error { panic("x") },
	} {
		f.queueFunc(name, func(ctx sdk.Context, _ expected.CommandRequest) ([]pledgeway.EffectRef, error) {
			ctx.GasMeter().ConsumeGas(5_000_000, "work")
			return nil, end()
		})
		before := f.ctx.GasMeter().GasConsumed()
		f.execute(name)
		require.Greater(t, f.ctx.GasMeter().GasConsumed()-before, uint64(5_000_000), name)
	}
}

func TestReentrantHandler(t *testing.T) {
	f := withTopic(t, nil)
	f.enqueue(testMsg("other", "succeed"))
	f.queueFunc("c", func(ctx sdk.Context, _ expected.CommandRequest) ([]pledgeway.EffectRef, error) {
		_, err := f.msg.Execute(ctx, &types.MsgExecute{Executor: worker, Topic: topicID, CommandId: "c"})
		require.ErrorIs(t, err, pledgeway.ErrState)
		_, err = f.msg.CancelCommand(ctx, &types.MsgCancelCommand{Signer: erp, Topic: topicID, CommandId: "c"})
		require.ErrorIs(t, err, pledgeway.ErrState)
		// Other work in the same topic is allowed, and moves its sequence.
		_, err = f.msg.PublishEvent(ctx, &types.MsgPublishEvent{Publisher: erp, OperationId: "inner", Topic: topicID, Schema: schema})
		require.NoError(t, err)
		_, err = f.msg.Execute(ctx, &types.MsgExecute{Executor: worker, Topic: topicID, CommandId: "other"})
		require.NoError(t, err)
		return nil, nil
	})
	got := f.execute("c")
	require.Equal(t, succeeded, got.State)
	require.Equal(t, 1, f.handler.calls)
	require.EqualValues(t, 5, got.ResultSequence)
	require.Len(t, f.replay(0, 0), 5)
	f.export()
}

// Removing a handler from the topic stops queued work without ending it.
func TestHandlerRemovedFromTopic(t *testing.T) {
	f := withTopic(t, nil)
	f.enqueue(testMsg("c", "succeed"))
	f.update(func(s *types.Topic) { s.Handlers = nil })
	got := f.execute("c")
	require.Equal(t, pending, got.State)
	require.Equal(t, "pledgeway/12: the type or handler is not enabled", got.LastAttempt.Reason)
	f.update(func(s *types.Topic) { s.Handlers = []string{expected.HandlerTest} })
	require.Equal(t, succeeded, f.execute("c").State)
}

func TestRegisterHandlerTwice(t *testing.T) {
	f := newFixture(t)
	require.Panics(t, func() { f.k.RegisterHandler(funcName, 2, f.handler) })
	require.Panics(t, func() { f.k.RegisterHandler(funcName, 0, f.handler) })
	require.NotPanics(t, func() { f.k.RegisterHandler(funcName, 3, f.handler) })
}
