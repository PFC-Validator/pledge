package keeper_test

import (
	"fmt"
	"strings"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/query"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/terra-money/core/v2/x/dispatch/types"
)

func TestQueriesArePaged(t *testing.T) {
	f, _ := toCounter(t)
	p := types.DefaultParams()
	p.MaxPageSize = 2
	_, err := f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: authority, Params: p})
	require.NoError(t, err)
	want := map[string]bool{}
	for i := range 5 {
		want[f.send(increment(fmt.Sprint("op-", i))).Call] = true
	}
	page, pages := &query.PageRequest{Limit: 100}, 0
	for page != nil {
		res, err := f.query.Calls(f.ctx, &types.QueryCallsRequest{Origin: "acme/alice", Pagination: page})
		require.NoError(t, err)
		require.LessOrEqual(t, len(res.Calls), 2)
		for _, c := range res.Calls {
			require.True(t, want[c.Id])
			delete(want, c.Id)
		}
		pages++
		page = nil
		if len(res.Pagination.NextKey) > 0 {
			page = &query.PageRequest{Key: res.Pagination.NextKey}
		}
	}
	require.Empty(t, want)
	require.Equal(t, 3, pages)

	bindings, err := f.query.Bindings(f.ctx, &types.QueryBindingsRequest{})
	require.NoError(t, err)
	require.Len(t, bindings.Bindings, 2)

	_, err = f.query.Call(f.ctx, &types.QueryCallRequest{Id: "x"})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	_, err = f.query.Call(f.ctx, &types.QueryCallRequest{Id: strings.Repeat("ab", 32)})
	require.Equal(t, codes.NotFound, status.Code(err))
	_, err = f.query.Binding(f.ctx, &types.QueryBindingRequest{Id: "acme/none"})
	require.Equal(t, codes.NotFound, status.Code(err))
	caller, err := f.query.Caller(f.ctx, &types.QueryCallerRequest{Runtime: types.Runtime_RUNTIME_NATIVE, Address: alice})
	require.NoError(t, err)
	require.Equal(t, types.Caller(types.Runtime_RUNTIME_NATIVE, alice).String(), caller.Caller)
	require.Equal(t, types.Replier().String(), caller.Replier)
}

// TestEventsFollowACall checks the names and IDs that the spec promises.
func TestEventsFollowACall(t *testing.T) {
	f, contract := fromContract(t, (*fixture).deployOrigin, "on_reply")
	f.ctx = f.ctx.WithEventManager(sdk.NewEventManager())
	m := publish(contract, "one")
	m.ReplyMethod, m.ReplyGasLimit = "on_reply", 200_000
	require.NoError(t, f.emit(contract, m))
	call := f.only("acme/contract")
	f.run(call.Command)
	call = f.call(call.Id)
	f.run(call.ReplyCommand)

	var got []string
	for _, e := range f.ctx.EventManager().Events() {
		id, ok := e.GetAttribute("object_id")
		if !ok || id.Value != call.Id {
			continue
		}
		command, _ := e.GetAttribute("command")
		operation, _ := e.GetAttribute("operation_id")
		version, _ := e.GetAttribute("module_version")
		require.Equal(t, "one", operation.Value)
		require.Equal(t, "1", version.Value)
		got = append(got, e.Type+" "+command.Value)
	}
	require.Equal(t, []string{
		types.EventCallQueued + " " + call.Command,
		types.EventDestinationResolved + " " + call.Command,
		types.EventReplyQueued + " " + call.ReplyCommand,
		types.EventReplyDelivered + " " + call.ReplyCommand,
	}, got)
}
