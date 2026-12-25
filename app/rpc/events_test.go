package rpc_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	abci "github.com/cometbft/cometbft/abci/types"
	"github.com/cometbft/cometbft/config"
	"github.com/cometbft/cometbft/libs/log"
	"github.com/cometbft/cometbft/rpc/core"
	"github.com/cometbft/cometbft/rpc/jsonrpc/server"
	"github.com/cometbft/cometbft/types"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

// Exercise the patched dependency through its public RPC boundary.
func eventSocket(t *testing.T, compress bool) (*types.EventBus, *websocket.Conn) {
	t.Helper()
	bus := types.NewEventBus()
	require.NoError(t, bus.Start())
	t.Cleanup(func() { require.NoError(t, bus.Stop()) })
	cfg := config.DefaultRPCConfig()
	require.False(t, cfg.WebSocketCompression)
	cfg.WebSocketCompression = compress
	env := core.Environment{Config: *cfg, EventBus: bus, Logger: log.NewNopLogger()}
	ws := server.NewWebsocketManager(env.GetRoutes(), server.ReadLimit(1024))
	ws.EnableCompression = cfg.WebSocketCompression
	ws.SetLogger(env.Logger)
	srv := httptest.NewServer(http.HandlerFunc(ws.WebsocketHandler))
	t.Cleanup(srv.Close)
	dialer := websocket.Dialer{EnableCompression: true}
	conn, resp, err := dialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })
	require.Equal(t, compress, strings.Contains(resp.Header.Get("Sec-WebSocket-Extensions"), "permessage-deflate"))
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(10*time.Second)))
	return bus, conn
}

type response struct {
	ID     int             `json:"id"`
	Error  json.RawMessage `json:"error"`
	Result json.RawMessage `json:"result"`
}

func readEvent(t *testing.T, conn *websocket.Conn) response {
	t.Helper()
	var resp response
	require.NoError(t, conn.ReadJSON(&resp))
	require.Empty(t, resp.Error, string(resp.Error))
	require.Equal(t, 1, resp.ID)
	return resp
}

func subscribe(t *testing.T, conn *websocket.Conn, params any) {
	t.Helper()
	require.NoError(t, conn.WriteJSON(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "subscribe", "params": params}))
	require.JSONEq(t, "{}", string(readEvent(t, conn).Result))
}

func TestSlimTx(t *testing.T) {
	bus, conn := eventSocket(t, true)
	const q = "tm.event='Tx' AND tx.height>=5 AND transfer.recipient='alice' AND transfer.amount=7"
	subscribe(t, conn, map[string]any{"query": q, "slim": true})
	transfer := func(recipient, amount string) abci.Event {
		return abci.Event{Type: "transfer", Attributes: []abci.EventAttribute{
			{Key: "recipient", Value: recipient}, {Key: "amount", Value: amount},
		}}
	}
	publish := func(height int64, events ...abci.Event) {
		require.NoError(t, bus.PublishEventTx(types.EventDataTx{TxResult: abci.TxResult{
			Height: height, Index: 2, Tx: []byte("payload"), Result: abci.ExecTxResult{Events: events, Log: "omitted"},
		}}))
	}
	match := transfer("alice", "7")
	publish(4, match)
	// The flattened transaction matches, but neither individual transfer does.
	publish(5, transfer("alice", "2"), transfer("bob", "7"))
	publish(6, transfer("bob", "7"), match, match)
	frame := readEvent(t, conn)
	want, err := json.Marshal([]abci.Event{match, match})
	require.NoError(t, err)
	require.JSONEq(t, fmt.Sprintf(`{"height":"6","tx":{"hash":"%X","index":2,"code":0},"events":%s}`, types.Tx("payload").Hash(), want), string(frame.Result))
	require.NoError(t, conn.WriteJSON(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "unsubscribe", "params": map[string]string{"query": q}}))
	require.JSONEq(t, "{}", string(readEvent(t, conn).Result))
}

func TestSlimBlockEvents(t *testing.T) {
	bus, conn := eventSocket(t, false)
	subscribe(t, conn, map[string]any{"query": "tm.event='NewBlockEvents' AND mint.amount EXISTS", "slim": true})
	event := abci.Event{Type: "mint", Attributes: []abci.EventAttribute{{Key: "amount", Value: "4"}}}
	require.NoError(t, bus.PublishEventNewBlockEvents(types.EventDataNewBlockEvents{Height: 7, Events: []abci.Event{{Type: "other"}, event}}))
	want, err := json.Marshal(event)
	require.NoError(t, err)
	require.JSONEq(t, fmt.Sprintf(`{"height":"7","events":[%s]}`, want), string(readEvent(t, conn).Result))
}

func TestSlimNewBlock(t *testing.T) {
	bus, conn := eventSocket(t, false)
	subscribe(t, conn, map[string]any{"query": "tm.event='NewBlock'", "slim": true})
	block := &types.Block{
		Header: types.Header{Height: 8, Time: time.Unix(1, 0).UTC()},
		Data:   types.Data{Txs: types.Txs{types.Tx("omitted")}},
	}
	require.NoError(t, bus.PublishEventNewBlock(types.EventDataNewBlock{Block: block}))
	require.JSONEq(t, `{"height":"8","time":"1970-01-01T00:00:01Z"}`, string(readEvent(t, conn).Result))
}

func TestHeaderWireFormats(t *testing.T) {
	const q = "tm.event='NewBlockHeader'"
	for _, tc := range []struct {
		name   string
		params any
		slim   bool
	}{
		{"positional", []string{q}, false},
		{"named", map[string]any{"query": q}, false},
		{"disabled", map[string]any{"query": q, "slim": false}, false},
		{"compact", map[string]any{"query": q, "slim": true}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bus, conn := eventSocket(t, false)
			subscribe(t, conn, tc.params)
			require.NoError(t, bus.PublishEventNewBlockHeader(types.EventDataNewBlockHeader{Header: types.Header{Height: 9, Time: time.Unix(1, 0).UTC()}}))
			frame := readEvent(t, conn)
			if tc.slim {
				require.JSONEq(t, `{"height":"9","time":"1970-01-01T00:00:01Z"}`, string(frame.Result))
			} else {
				var result map[string]any
				require.NoError(t, json.Unmarshal(frame.Result, &result))
				require.Equal(t, q, result["query"])
				require.Contains(t, result, "data")
				require.Contains(t, result, "events")
			}
		})
	}
}

func TestInvalidSlimSubscription(t *testing.T) {
	_, conn := eventSocket(t, true)
	for _, params := range []map[string]any{
		{"query": "tm.event='Vote'", "slim": true},
		{"query": "tm.event='Tx'", "slim": "yes"},
		{"query": "tm.event='NewBlockHeader' AND transfer.amount EXISTS", "slim": true},
		{"query": "tm.event='Tx'", "padding": strings.Repeat("a", 2048)},
	} {
		require.NoError(t, conn.WriteJSON(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "subscribe", "params": params}))
		var resp response
		require.NoError(t, conn.ReadJSON(&resp))
		require.NotEmpty(t, resp.Error)
	}
}
