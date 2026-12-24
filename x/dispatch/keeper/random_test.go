package keeper_test

import (
	"fmt"
	"math/rand"
	"testing"

	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/dispatch/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	topicstypes "github.com/terra-money/core/v2/x/topics/types"
)

// TestRandomDeliveries sends calls in both directions and interferes at
// random: repeated and starved executions, cancelled commands, broken
// callbacks, expiry and restarts. Each side's own state must then show exactly
// one effect for each call that succeeded and one callback for each reply.
func TestRandomDeliveries(t *testing.T) {
	for seed := range int64(6) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			r := rand.New(rand.NewSource(seed))
			f, contract := fromContract(t, (*fixture).deployOrigin, "on_reply")
			counter := f.deployCounter()
			topic, err := f.queueGet.Topic(f.ctx, &topicstypes.QueryTopicRequest{Id: queue})
			require.NoError(t, err)
			topic.Topic.Publishers = append(topic.Topic.Publishers, alice)
			_, err = f.queueMsg.UpdateTopic(f.ctx, &topicstypes.MsgUpdateTopic{Owner: owner, Topic: topic.Topic})
			require.NoError(t, err)
			f.register(contractBinding("acme/counter", counter, "counter/1", "increment"))
			f.register(accountBinding("acme/alice", alice))
			_, err = f.msg.AcceptBinding(f.ctx, &types.MsgAcceptBinding{Signer: alice, Binding: "acme/alice"})
			require.NoError(t, err)

			all := func() (calls []types.Call) {
				for _, origin := range []string{"acme/alice", "acme/contract"} {
					res, err := f.query.Calls(f.ctx, &types.QueryCallsRequest{Origin: origin})
					require.NoError(t, err)
					calls = append(calls, res.Calls...)
				}
				return calls
			}
			check := func() {
				t.Helper()
				counted, published, replies := 0, 0, 0
				for _, c := range all() {
					switch {
					case c.State != types.CallState_CALL_STATE_SUCCEEDED:
					case c.Terms.Origin == "acme/alice":
						counted++
					default:
						published++
					}
					if c.ReplyState == types.ReplyState_REPLY_STATE_DELIVERED {
						replies++
					}
				}
				require.Equal(t, counted-1, f.count(counter, types.Caller(types.Runtime_RUNTIME_NATIVE, alice).String()))
				require.Len(t, f.journal(), published)
				got := 0
				if raw := f.raw(contract, "count"); raw != "" {
					got = int(raw[0] - '0')
				}
				require.Equal(t, replies, got)
			}

			for step := range 150 {
				var c types.Call
				if calls := all(); len(calls) > 0 {
					c = calls[r.Intn(len(calls))]
				}
				command := c.Command
				if c.ReplyCommand != "" && r.Intn(3) > 0 {
					command = c.ReplyCommand
				}
				deadline := pledgeway.Deadline{Height: f.ctx.BlockHeight() + 1 + int64(r.Intn(8))}
				switch action := r.Intn(12); {
				case action < 2 && step < 100:
					m := increment(fmt.Sprintf("a%d", step))
					m.Deadline = deadline
					f.send(m)
				case action < 4 && step < 100:
					m := publish(contract, fmt.Sprintf("c%d", step))
					m.Deadline, m.ReplyMethod, m.ReplyGasLimit = deadline, "on_reply", 200_000
					require.NoError(t, f.emit(contract, m))
				case action < 8 && command != "":
					f.run(command)
				case action == 8 && command != "":
					ctx, write := f.ctx.WithGasMeter(storetypes.NewGasMeter(250_000)).CacheContext()
					func() {
						defer func() { _ = recover() }() // the transaction ran out of gas
						if _, err := f.queueMsg.Execute(ctx, &topicstypes.MsgExecute{Executor: worker, Topic: queue, CommandId: command}); err == nil {
							write()
						}
					}()
				case action == 9 && command != "":
					_, _ = f.queueMsg.CancelCommand(f.ctx, &topicstypes.MsgCancelCommand{Signer: owner, Topic: queue, CommandId: command})
					if r.Intn(2) == 0 {
						_ = f.tx(requeue(f, c))
					}
				case action == 10:
					require.NoError(t, f.execute(contract, stranger, object{[]string{"jam", "unjam"}[r.Intn(2)]: object{}}))
				default:
					f.blocks(1)
					f.restart()
				}
				check()
			}

			// Every reply still gets through once the callback works.
			require.NoError(t, f.execute(contract, stranger, object{"unjam": object{}}))
			for _, c := range all() {
				if c.ReplyState == types.ReplyState_REPLY_STATE_PENDING {
					_ = f.tx(requeue(f, c))
					require.Equal(t, succeeded, f.run(f.call(c.Id).ReplyCommand).State)
				}
			}
			check()
		})
	}
}

func requeue(f *fixture, c types.Call) func(sdk.Context) error {
	return func(ctx sdk.Context) error {
		_, err := f.msg.RequeueCall(ctx, &types.MsgRequeueCall{Signer: c.Terms.OriginAddress, Call: c.Id})
		return err
	}
}
