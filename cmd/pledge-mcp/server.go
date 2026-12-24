package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
)

// protocolVersions are the MCP revisions this server speaks, the preferred
// one first.
var protocolVersions = []string{"2025-11-25", "2025-06-18"}

// maxLine bounds one request. A transaction is far smaller.
const maxLine = 1 << 20

// JSON-RPC error codes.
const (
	codeParse          = -32700
	codeInvalidRequest = -32600
	codeNoMethod       = -32601
	codeInvalidParams  = -32602
)

const instructions = "Prepare with prepare_intent and prepare_transaction, sign with your own wallet, then relay with submit_intent or enqueue_command. " +
	"Relaying is not execution: read the committed outcome with get_result. An error or a timeout does not prove that nothing happened."

type request struct {
	Version string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type response struct {
	Version string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// server answers one client, one request at a time.
type server struct {
	tools       []tool
	initialized bool
}

func newServer(r *relay) *server { return &server{tools: r.tools()} }

// serve reads one message a line until the input ends.
func (s *server) serve(ctx context.Context, in io.Reader, out io.Writer) error {
	lines := bufio.NewScanner(in)
	lines.Buffer(nil, maxLine)
	for lines.Scan() {
		line := bytes.TrimSpace(lines.Bytes())
		if len(line) == 0 {
			continue
		}
		res := s.answer(ctx, line)
		if res == nil {
			continue
		}
		b, err := json.Marshal(res)
		if err != nil {
			return err
		}
		if _, err := out.Write(append(b, '\n')); err != nil {
			return err
		}
	}
	return lines.Err()
}

// answer returns nil for a notification.
func (s *server) answer(ctx context.Context, line []byte) *response {
	null := json.RawMessage("null")
	if !json.Valid(line) {
		return &response{Version: "2.0", ID: null, Error: &rpcError{codeParse, "not JSON"}}
	}
	var req request
	if err := json.Unmarshal(line, &req); err != nil || req.Version != "2.0" || req.Method == "" {
		return &response{Version: "2.0", ID: null, Error: &rpcError{codeInvalidRequest, "not a JSON-RPC 2.0 request"}}
	}
	if len(req.ID) == 0 {
		return nil
	}
	if req.ID[0] != '"' && req.ID[0] != '-' && (req.ID[0] < '0' || req.ID[0] > '9') {
		return &response{Version: "2.0", ID: null, Error: &rpcError{codeInvalidRequest, "the ID must be a string or a number"}}
	}
	res := &response{Version: "2.0", ID: req.ID}
	result, err := s.call(ctx, req)
	if err != nil {
		res.Error = err
	} else {
		res.Result = result
	}
	return res
}

func (s *server) call(ctx context.Context, req request) (any, *rpcError) {
	switch req.Method {
	case "ping":
		return struct{}{}, nil
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil || p.ProtocolVersion == "" {
			return nil, &rpcError{codeInvalidParams, "protocolVersion is required"}
		}
		version := protocolVersions[0]
		if slices.Contains(protocolVersions, p.ProtocolVersion) {
			version = p.ProtocolVersion
		}
		s.initialized = true
		return map[string]any{
			"protocolVersion": version,
			"capabilities":    map[string]any{"tools": struct{}{}},
			"serverInfo":      map[string]any{"name": "pledge-mcp", "version": "1"},
			"instructions":    instructions,
		}, nil
	}
	if !s.initialized {
		return nil, &rpcError{codeInvalidRequest, "initialize first"}
	}
	switch req.Method {
	case "tools/list":
		return map[string]any{"tools": s.tools}, nil
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return nil, &rpcError{codeInvalidParams, "name and arguments are required"}
		}
		i := slices.IndexFunc(s.tools, func(t tool) bool { return t.Name == p.Name })
		if i < 0 {
			return nil, &rpcError{codeInvalidParams, fmt.Sprintf("unknown tool %.80q", p.Name)}
		}
		if len(p.Arguments) == 0 {
			p.Arguments = json.RawMessage("{}")
		}
		ctx, cancel := context.WithTimeout(ctx, callTimeout)
		defer cancel()
		return toolResult(s.tools[i].run(ctx, p.Arguments)), nil
	}
	return nil, &rpcError{codeNoMethod, fmt.Sprintf("unknown method %.80q", req.Method)}
}

// tool is one entry of tools/list.
type tool struct {
	Name         string         `json:"name"`
	Description  string         `json:"description"`
	InputSchema  map[string]any `json:"inputSchema"`
	OutputSchema map[string]any `json:"outputSchema"`
	Annotations  annotations    `json:"annotations"`

	run func(ctx context.Context, arguments json.RawMessage) (any, error)
}

// annotations tell a client which tools only read. Repeating a relayed
// transaction has no second effect.
type annotations struct {
	ReadOnly    bool `json:"readOnlyHint"`
	Destructive bool `json:"destructiveHint"`
	Idempotent  bool `json:"idempotentHint"`
}

type callResult struct {
	Content    []content `json:"content"`
	Structured any       `json:"structuredContent,omitempty"`
	IsError    bool      `json:"isError,omitempty"`
}

type content struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// toolResult reports a failure as a result, so that the model sees it. A
// failure of the chain keeps the chain's own code.
func toolResult(v any, err error) callResult {
	if err != nil {
		var failed *chainError
		if errors.As(err, &failed) {
			b, _ := json.Marshal(failed)
			return callResult{Content: []content{{"text", string(b)}}, IsError: true}
		}
		return callResult{Content: []content{{"text", err.Error()}}, IsError: true}
	}
	b, err := json.Marshal(v)
	if err != nil {
		return callResult{Content: []content{{"text", err.Error()}}, IsError: true}
	}
	return callResult{Content: []content{{"text", string(b)}}, Structured: json.RawMessage(b)}
}
