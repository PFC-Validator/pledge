package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/query"
	txtypes "github.com/cosmos/cosmos-sdk/types/tx"
	"github.com/cosmos/cosmos-sdk/types/tx/signing"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/cosmos/gogoproto/proto"

	agents "github.com/terra-money/core/v2/x/agents/types"
	collateral "github.com/terra-money/core/v2/x/collateral/types"
	intents "github.com/terra-money/core/v2/x/intents/types"
	obligations "github.com/terra-money/core/v2/x/obligations/types"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	topics "github.com/terra-money/core/v2/x/topics/types"
)

func (r *relay) tools() []tool {
	read := annotations{ReadOnly: true, Idempotent: true}
	write := annotations{Idempotent: true}
	base64 := func(description string) map[string]any {
		return map[string]any{"type": "string", "contentEncoding": "base64", "description": description}
	}
	signed := object(map[string]any{
		"body_bytes": base64("from prepare_transaction"), "auth_info_bytes": base64("from prepare_transaction"),
		"signatures": map[string]any{"type": "array", "items": base64("64-byte signature over the SHA-256 of sign_bytes"), "minItems": 1},
	}, "body_bytes", "auth_info_bytes", "signatures")
	relayedAs := func(more map[string]any) map[string]any {
		more["tx_hash"], more["already_known"] = text("pass it to get_result"), map[string]any{"type": "boolean"}
		return object(more)
	}
	pageKey := base64("pagination.next_key of the page before")
	return []tool{
		{
			Name:         "list_intent_types",
			Description:  "Discover the published intent types: schema, schema hash, handler and fill rule.",
			InputSchema:  object(map[string]any{"namespace": text("limits the list to one publisher"), "page_key": pageKey}),
			OutputSchema: schemaOf(&intents.QueryTypesResponse{}), Annotations: read, run: r.listTypes,
		},
		{
			Name:         "list_mandates",
			Description:  "List the mandates of one principal or one delegate.",
			InputSchema:  object(map[string]any{"principal": text("address"), "delegate": text("address"), "page_key": pageKey}),
			OutputSchema: schemaOf(&agents.QueryMandatesResponse{}), Annotations: read, run: r.listMandates,
		},
		{
			Name:        "get_mandate",
			Description: "Read a mandate: its limits, what is spent, reserved and left, and why it cannot pay now, if it cannot.",
			InputSchema: object(map[string]any{"mandate_id": text("64 hex digits")}, "mandate_id"),
			OutputSchema: object(map[string]any{
				"mandate": schemaOf(&agents.Mandate{}), "remaining": schemaOf(&agents.QueryRemainingResponse{}),
			}),
			Annotations: read, run: r.getMandate,
		},
		{
			Name: "prepare_intent",
			Description: "Complete an intent and return what its signer signs: the principal, or with mandate_id the delegate. " +
				"Fills in chain_id and schema_hash, and under a mandate the principal and the start of the nonce. Changes nothing.",
			InputSchema: object(map[string]any{
				"doc":        schemaOf(&intents.IntentDoc{}),
				"mandate_id": text("the mandate a delegate signs under"),
				"payload_json": map[string]any{"type": "object", "description": "the payload in JSON, in place of doc.payload, for handler " +
					expected.HandlerFund + " (pledge.obligations.v1.FundPayload) or " + expected.HandlerGuarantee + " (pledge.collateral.v1.GuaranteePayload)"},
			}, "doc"),
			OutputSchema: object(map[string]any{
				"intent_id": text("the ID the chain will give it"), "doc": schemaOf(&intents.IntentDoc{}),
				"signing_bytes": base64("sign the SHA-256 of these with secp256k1, unless the signer also sends the transaction"),
				"signer":        text("whose signature it needs"),
			}),
			Annotations: read, run: r.prepareIntent,
		},
		{
			Name: "prepare_transaction",
			Description: "Build an unsigned transaction with the messages that submit_intent and enqueue_command relay, and return its sign bytes. " +
				"Any account can send it and pay the fees. Sends nothing.",
			InputSchema: object(map[string]any{
				"messages": map[string]any{"type": "array", "minItems": 1, "maxItems": 2, "items": map[string]any{"type": "object"},
					"description": "protobuf JSON with @type: " + strings.Join(relayable(), ", ")},
				"fill":        schemaOf(&intents.FillCommand{}),
				"public_key":  base64("33-byte secp256k1 key of the sender"),
				"gas_limit":   integer("gas"),
				"fee":         text("such as 5000uluna, empty for none"),
				"fee_granter": text("an account whose x/feegrant allowance pays the fee, such as the mandate's fee_sponsor"),
			}, "messages", "public_key", "gas_limit"),
			OutputSchema: object(map[string]any{
				"body_bytes": base64(""), "auth_info_bytes": base64(""), "sign_bytes": base64("sign the SHA-256 of these with secp256k1"),
				"sender": text("address of public_key"),
			}),
			Annotations: read, run: r.prepareTransaction,
		},
		{
			Name:         "submit_intent",
			Description:  "Relay a signed transaction that submits one intent, and may also fill it. The chain decides whether its signer has the authority.",
			InputSchema:  signed,
			OutputSchema: relayedAs(map[string]any{"intent_id": text("the intent's ID")}), Annotations: write, run: r.submitIntent,
		},
		{
			Name:         "enqueue_command",
			Description:  "Relay a signed transaction that queues one command on a topic.",
			InputSchema:  signed,
			OutputSchema: relayedAs(map[string]any{"topic": text(""), "command_id": text("")}), Annotations: write, run: r.enqueue,
		},
		{
			Name:        "read_topic",
			Description: "Read a topic's entries after a cursor. Keep the returned cursor to resume, also after a restart.",
			InputSchema: object(map[string]any{
				"topic": text("namespace/name"), "after": integer("the last sequence you have, 0 for the start"), "limit": integer("entries"),
			}, "topic"),
			OutputSchema: schemaOf(&topics.QueryEntriesResponse{}), Annotations: read, run: r.readTopic,
		},
		{
			Name:        "get_result",
			Description: "Read the committed outcome of a command (topic and command_id), an intent (intent_id) or a transaction (tx_hash).",
			InputSchema: object(map[string]any{
				"topic": text("with command_id"), "command_id": text("with topic"), "intent_id": text("64 hex digits"), "tx_hash": text("64 hex digits"),
			}),
			OutputSchema: object(map[string]any{
				"command": schemaOf(&topics.Command{}), "intent": schemaOf(&intents.QueryIntentResponse{}),
				"transaction": object(map[string]any{
					"tx_hash": text(""), "height": integer(""), "codespace": text("empty on success"), "code": integer("0 on success"), "log": text(""),
					"responses": map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
				}),
			}),
			Annotations: read, run: r.getResult,
		},
	}
}

func (r *relay) listTypes(ctx context.Context, arguments json.RawMessage) (any, error) {
	var a struct {
		Namespace string `json:"namespace"`
		PageKey   []byte `json:"page_key"`
	}
	if err := decode(arguments, &a); err != nil {
		return nil, err
	}
	return r.json(r.intents.Types(ctx, &intents.QueryTypesRequest{Namespace: a.Namespace, Pagination: &query.PageRequest{Key: a.PageKey}}))
}

func (r *relay) listMandates(ctx context.Context, arguments json.RawMessage) (any, error) {
	var a struct {
		Principal string `json:"principal"`
		Delegate  string `json:"delegate"`
		PageKey   []byte `json:"page_key"`
	}
	if err := decode(arguments, &a); err != nil {
		return nil, err
	}
	return r.json(r.agents.Mandates(ctx, &agents.QueryMandatesRequest{
		Principal: a.Principal, Delegate: a.Delegate, Pagination: &query.PageRequest{Key: a.PageKey},
	}))
}

func (r *relay) getMandate(ctx context.Context, arguments json.RawMessage) (any, error) {
	var a struct {
		MandateID string `json:"mandate_id"`
	}
	if err := decode(arguments, &a); err != nil {
		return nil, err
	}
	res, err := r.agents.Mandate(ctx, &agents.QueryMandateRequest{Id: a.MandateID})
	if err != nil {
		return nil, queryError(err)
	}
	mandate, err := r.json(&res.Mandate, nil)
	if err != nil {
		return nil, err
	}
	remaining, err := r.json(r.agents.Remaining(ctx, &agents.QueryRemainingRequest{Id: a.MandateID}))
	if err != nil {
		return nil, err
	}
	return map[string]any{"mandate": mandate, "remaining": remaining}, nil
}

// payloads are the types this program can encode, by the handler that reads
// them. Any other payload comes encoded.
var payloads = map[string]func() proto.Message{
	expected.HandlerFund:      func() proto.Message { return &obligations.FundPayload{} },
	expected.HandlerGuarantee: func() proto.Message { return &collateral.GuaranteePayload{} },
}

func (r *relay) prepareIntent(ctx context.Context, arguments json.RawMessage) (any, error) {
	var a struct {
		Doc         json.RawMessage `json:"doc"`
		MandateID   string          `json:"mandate_id"`
		PayloadJSON json.RawMessage `json:"payload_json"`
	}
	if err := decode(arguments, &a); err != nil {
		return nil, err
	}
	var doc intents.IntentDoc
	if err := r.cdc.UnmarshalJSON(a.Doc, &doc); err != nil {
		return nil, fmt.Errorf("doc: %w", err)
	}
	if doc.ChainId == "" {
		doc.ChainId = r.chainID
	}
	if doc.ChainId != r.chainID {
		return nil, fmt.Errorf("the intent is for chain %q, and this server serves %q", doc.ChainId, r.chainID)
	}
	res, err := r.intents.Type(ctx, &intents.QueryTypeRequest{Name: doc.Type, Version: doc.TypeVersion})
	if err != nil {
		return nil, queryError(err)
	}
	if len(doc.SchemaHash) == 0 {
		doc.SchemaHash = res.Type.SchemaHash
	}
	if len(a.PayloadJSON) > 0 {
		payload, ok := payloads[res.Type.Handler]
		if !ok || len(doc.Payload) > 0 {
			return nil, fmt.Errorf("payload_json cannot be used here: encode the payload of handler %s into doc.payload", res.Type.Handler)
		}
		m := payload()
		if err := r.cdc.UnmarshalJSON(a.PayloadJSON, m); err != nil {
			return nil, fmt.Errorf("payload_json: %w", err)
		}
		if doc.Payload, err = proto.Marshal(m); err != nil {
			return nil, err
		}
	}
	signer := doc.Principal
	if a.MandateID != "" {
		res, err := r.agents.Mandate(ctx, &agents.QueryMandateRequest{Id: a.MandateID})
		if err != nil {
			return nil, queryError(err)
		}
		signer = res.Mandate.Terms.Delegate
		if doc.Principal == "" {
			doc.Principal = res.Mandate.Terms.Principal
		}
		if prefix := agents.NoncePrefix(res.Mandate.Id); !strings.HasPrefix(doc.Nonce, prefix) {
			doc.Nonce = prefix + doc.Nonce
		}
	}
	// The chain may allow less, and answers for itself.
	if err := doc.Validate(intents.Ceilings()); err != nil {
		return nil, err
	}
	signingBytes, id, err := doc.SigningBytes()
	if err != nil {
		return nil, err
	}
	if a.MandateID != "" {
		if signingBytes, err = (agents.DelegatedIntent{MandateId: a.MandateID, Doc: doc}).SigningBytes(); err != nil {
			return nil, err
		}
	}
	complete, err := r.json(&doc, nil)
	if err != nil {
		return nil, err
	}
	return map[string]any{"intent_id": id, "doc": complete, "signing_bytes": signingBytes, "signer": signer}, nil
}

// relayable are the messages this program passes on.
func relayable() []string {
	return []string{
		sdk.MsgTypeURL(&agents.MsgSubmitDelegated{}), sdk.MsgTypeURL(&intents.MsgSubmitIntent{}),
		sdk.MsgTypeURL(&intents.MsgFill{}), sdk.MsgTypeURL(&topics.MsgEnqueue{}),
	}
}

func (r *relay) prepareTransaction(ctx context.Context, arguments json.RawMessage) (any, error) {
	var a struct {
		Messages   []json.RawMessage `json:"messages"`
		Fill       json.RawMessage   `json:"fill"`
		PublicKey  []byte            `json:"public_key"`
		GasLimit   uint64            `json:"gas_limit"`
		Fee        string            `json:"fee"`
		FeeGranter string            `json:"fee_granter"`
	}
	if err := decode(arguments, &a); err != nil {
		return nil, err
	}
	if len(a.PublicKey) != secp256k1.PubKeySize {
		return nil, fmt.Errorf("public_key must have %d bytes", secp256k1.PubKeySize)
	}
	fee, err := sdk.ParseCoinsNormalized(a.Fee)
	if err != nil {
		return nil, fmt.Errorf("fee: %w", err)
	}
	msgs := make([]sdk.Msg, len(a.Messages))
	for i, raw := range a.Messages {
		if err := r.cdc.UnmarshalInterfaceJSON(raw, &msgs[i]); err != nil {
			return nil, fmt.Errorf("message %d: %w", i, err)
		}
	}
	if len(a.Fill) > 0 {
		enqueue, ok := only[*topics.MsgEnqueue](msgs)
		if !ok || len(enqueue.Body) > 0 {
			return nil, errors.New("fill is the body of one MsgEnqueue that has none")
		}
		var fill intents.FillCommand
		if err := r.cdc.UnmarshalJSON(a.Fill, &fill); err != nil {
			return nil, fmt.Errorf("fill: %w", err)
		}
		if err := fill.Validate(); err != nil {
			return nil, err
		}
		enqueue.Handler, enqueue.HandlerVersion = expected.HandlerIntentFill, 1
		if enqueue.Body, err = fill.Marshal(); err != nil {
			return nil, err
		}
	}
	if _, enqueue := only[*topics.MsgEnqueue](msgs); !enqueue {
		if _, err := r.intentOf(msgs); err != nil {
			return nil, err
		}
	}
	key := &secp256k1.PubKey{Key: a.PublicKey}
	sender := sdk.AccAddress(key.Address()).String()
	account, err := r.accounts.AccountInfo(ctx, &authtypes.QueryAccountInfoRequest{Address: sender})
	if err != nil {
		return nil, queryError(err)
	}
	packed, err := txtypes.SetMsgs(msgs)
	if err != nil {
		return nil, err
	}
	body, err := (&txtypes.TxBody{Messages: packed}).Marshal()
	if err != nil {
		return nil, err
	}
	packedKey, err := codectypes.NewAnyWithValue(key)
	if err != nil {
		return nil, err
	}
	auth, err := (&txtypes.AuthInfo{
		SignerInfos: []*txtypes.SignerInfo{{
			PublicKey: packedKey, Sequence: account.Info.Sequence,
			ModeInfo: &txtypes.ModeInfo{Sum: &txtypes.ModeInfo_Single_{Single: &txtypes.ModeInfo_Single{Mode: signing.SignMode_SIGN_MODE_DIRECT}}},
		}},
		Fee: &txtypes.Fee{Amount: fee, GasLimit: a.GasLimit, Granter: a.FeeGranter},
	}).Marshal()
	if err != nil {
		return nil, err
	}
	sign, err := (&txtypes.SignDoc{BodyBytes: body, AuthInfoBytes: auth, ChainId: r.chainID, AccountNumber: account.Info.AccountNumber}).Marshal()
	if err != nil {
		return nil, err
	}
	return map[string]any{"body_bytes": body, "auth_info_bytes": auth, "sign_bytes": sign, "sender": sender}, nil
}

// only returns the single message of a list, if it has type M.
func only[M sdk.Msg](msgs []sdk.Msg) (m M, ok bool) {
	if len(msgs) == 1 {
		m, ok = msgs[0].(M)
	}
	return m, ok
}

// intentOf checks that the messages submit one intent, and at most also fill
// it, and returns its ID.
func (r *relay) intentOf(msgs []sdk.Msg) (string, error) {
	var doc intents.IntentDoc
	if len(msgs) == 0 || len(msgs) > 2 {
		return "", errors.New("the transaction must have one submission and at most one fill")
	}
	switch m := msgs[0].(type) {
	case *intents.MsgSubmitIntent:
		doc = m.Doc
	case *agents.MsgSubmitDelegated:
		doc = m.Doc
	default:
		return "", fmt.Errorf("%s does not submit an intent", sdk.MsgTypeURL(m))
	}
	if doc.ChainId != r.chainID {
		return "", fmt.Errorf("the intent is for chain %.80q, and this server serves %q", doc.ChainId, r.chainID)
	}
	if err := doc.Validate(intents.Ceilings()); err != nil {
		return "", err
	}
	_, id, err := doc.SigningBytes()
	if err != nil {
		return "", err
	}
	if len(msgs) == 2 {
		if fill, ok := msgs[1].(*intents.MsgFill); !ok || fill.IntentId != id {
			return "", fmt.Errorf("the second message must fill intent %s", id)
		}
	}
	return id, nil
}

func (r *relay) submitIntent(ctx context.Context, arguments json.RawMessage) (any, error) {
	var tx signedTx
	if err := decode(arguments, &tx); err != nil {
		return nil, err
	}
	msgs, err := r.messages(tx)
	if err != nil {
		return nil, err
	}
	id, err := r.intentOf(msgs)
	if err != nil {
		return nil, err
	}
	sent, err := r.broadcast(ctx, tx)
	if err != nil {
		return nil, err
	}
	return struct {
		relayed
		IntentID string `json:"intent_id"`
	}{sent, id}, nil
}

func (r *relay) enqueue(ctx context.Context, arguments json.RawMessage) (any, error) {
	var tx signedTx
	if err := decode(arguments, &tx); err != nil {
		return nil, err
	}
	msgs, err := r.messages(tx)
	if err != nil {
		return nil, err
	}
	m, ok := only[*topics.MsgEnqueue](msgs)
	if !ok {
		return nil, errors.New("the transaction must have one MsgEnqueue and nothing else")
	}
	sent, err := r.broadcast(ctx, tx)
	if err != nil {
		return nil, err
	}
	return struct {
		relayed
		Topic     string `json:"topic"`
		CommandID string `json:"command_id"`
	}{sent, m.Topic, m.CommandId}, nil
}

func (r *relay) readTopic(ctx context.Context, arguments json.RawMessage) (any, error) {
	var a struct {
		Topic string `json:"topic"`
		After uint64 `json:"after"`
		Limit uint32 `json:"limit"`
	}
	if err := decode(arguments, &a); err != nil {
		return nil, err
	}
	return r.json(r.topics.Entries(ctx, &topics.QueryEntriesRequest{Topic: a.Topic, After: a.After, Limit: a.Limit}))
}

func (r *relay) getResult(ctx context.Context, arguments json.RawMessage) (any, error) {
	var a struct {
		Topic     string `json:"topic"`
		CommandID string `json:"command_id"`
		IntentID  string `json:"intent_id"`
		TxHash    string `json:"tx_hash"`
	}
	if err := decode(arguments, &a); err != nil {
		return nil, err
	}
	switch {
	case a.Topic != "" && a.CommandID != "" && a.IntentID == "" && a.TxHash == "":
		res, err := r.topics.Command(ctx, &topics.QueryCommandRequest{Topic: a.Topic, CommandId: a.CommandID})
		if err != nil {
			return nil, queryError(err)
		}
		command, err := r.json(&res.Command, nil)
		return map[string]any{"command": command}, err
	case a.IntentID != "" && a.Topic == "" && a.CommandID == "" && a.TxHash == "":
		intent, err := r.json(r.intents.Intent(ctx, &intents.QueryIntentRequest{Id: a.IntentID}))
		if err != nil {
			return nil, err
		}
		return map[string]any{"intent": intent}, nil
	case a.TxHash != "" && a.Topic == "" && a.CommandID == "" && a.IntentID == "":
		return r.transaction(ctx, a.TxHash)
	}
	return nil, errors.New("name a topic and command_id, an intent_id, or a tx_hash")
}

func (r *relay) transaction(ctx context.Context, hash string) (any, error) {
	res, err := r.txs.GetTx(ctx, &txtypes.GetTxRequest{Hash: hash})
	if err != nil {
		return nil, queryError(err)
	}
	t := res.TxResponse
	if t == nil {
		return nil, errors.New("the node returned no result")
	}
	responses := []json.RawMessage{}
	data, err := hex.DecodeString(t.Data)
	if err != nil {
		return nil, err
	}
	var msgs sdk.TxMsgData
	if err := proto.Unmarshal(data, &msgs); err != nil {
		return nil, err
	}
	for _, m := range msgs.MsgResponses {
		// A transaction may hold messages that this program does not know.
		b, err := codec.ProtoMarshalJSON(m, r.cdc.InterfaceRegistry())
		if err != nil {
			b, _ = json.Marshal(map[string]string{"@type": m.TypeUrl})
		}
		responses = append(responses, b)
	}
	return map[string]any{"transaction": map[string]any{
		"tx_hash": t.TxHash, "height": t.Height, "codespace": t.Codespace, "code": t.Code, "log": t.RawLog, "responses": responses,
	}}, nil
}
