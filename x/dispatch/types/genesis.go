package types

import (
	"bytes"

	"github.com/terra-money/core/v2/x/pledgeway"
)

// DefaultGenesis is a module without bindings.
func DefaultGenesis() *GenesisState { return &GenesisState{Params: DefaultParams()} }

type operationKey struct{ signer, id string }

// Validate refuses a state the module could not have reached.
func (g GenesisState) Validate() error {
	if err := g.Params.Validate(); err != nil {
		return err
	}
	bindings := make(map[string]Binding, len(g.Bindings))
	for _, b := range g.Bindings {
		if _, dup := bindings[b.Id]; dup {
			return invalid("binding %s appears twice", b.Id)
		}
		if err := b.validateStored(); err != nil {
			return err
		}
		bindings[b.Id] = b
	}
	calls := make(map[string]Call, len(g.Calls))
	for _, c := range g.Calls {
		if _, dup := calls[c.Id]; dup {
			return invalid("call %s appears twice", c.Id)
		}
		if err := c.validateStored(bindings); err != nil {
			return err
		}
		calls[c.Id] = c
	}
	for _, c := range g.Calls {
		if c.Terms.Parent == "" {
			continue
		}
		if p, ok := calls[c.Terms.Parent]; !ok || c.Terms.Depth != p.Terms.Depth+1 {
			return invalid("call %s does not follow its parent", c.Id)
		}
	}
	// Each call was made by one operation, and only calls have operations.
	seen := make(map[operationKey]bool, len(g.Operations))
	for _, o := range g.Operations {
		var res MsgSendCallResponse
		key := operationKey{o.Signer, o.OperationId}
		if seen[key] || len(o.Digest) != HashSize || o.Height < 0 || res.Unmarshal(o.Response) != nil {
			return invalid("operation %s is repeated or invalid", o.OperationId)
		}
		seen[key] = true
		if c, ok := calls[res.Call]; !ok || c.Terms.OriginAddress != o.Signer || c.Terms.OperationId != o.OperationId {
			return invalid("operation %s does not match its call", o.OperationId)
		}
	}
	if len(seen) != len(calls) {
		return invalid("%d calls have %d operations", len(calls), len(seen))
	}
	return nil
}

func (b Binding) validateStored() error {
	if err := b.Validate(Ceilings()); err != nil {
		return err
	}
	_, known := BindingState_name[int32(b.State)]
	if !known || b.State == BindingState_BINDING_STATE_UNSPECIFIED || b.CreatedHeight < 0 {
		return invalid("binding %s has an invalid state or height", b.Id)
	}
	accepted := b.AcceptedBy != ""
	if accepted {
		if _, err := pledgeway.Address("accepted_by", b.AcceptedBy); err != nil {
			return err
		}
	}
	if b.State == BindingState_BINDING_STATE_ACTIVE && !accepted || b.State == BindingState_BINDING_STATE_PROPOSED && accepted ||
		(b.CodeId != 0) != (accepted && b.Runtime == Runtime_RUNTIME_WASM) {
		return invalid("binding %s was accepted inconsistently", b.Id)
	}
	return nil
}

func (c Call) validateStored(bindings map[string]Binding) error {
	t, limits := c.Terms, Ceilings()
	id, err := t.ID()
	if err != nil {
		return err
	}
	if id != c.Id || !bytes.Equal(t.ArgsHash, pledgeway.Hash(c.Args)) {
		return invalid("call %.80q does not match its terms", c.Id)
	}
	if err := pledgeway.ValidateID(t.OperationId, pledgeway.MaxOperationIDLength); err != nil {
		return err
	}
	if err := t.Deadline.Validate(); err != nil {
		return err
	}
	origin, known := bindings[t.Origin]
	target, found := bindings[t.Target]
	if !known || !found || !origin.CanSend() || !target.CanReceive() || t.ChainId != origin.ChainId || t.ChainId != target.ChainId ||
		t.OriginRuntime != origin.Runtime || t.OriginAddress != origin.Address || t.Interface != target.Interface ||
		!target.Has(t.Method) || len(c.Args) > int(target.MaxArgsBytes) || t.GasLimit == 0 || t.GasLimit > target.MaxGas ||
		!t.Deadline.IsSet() || (t.Parent == "") != (t.Depth == 0) || t.Depth > limits.MaxDepth {
		return invalid("call %s does not match its bindings", c.Id)
	}
	if t.ReplyMethod == "" {
		if t.ReplyGasLimit != 0 || c.ReplyState != ReplyState_REPLY_STATE_RECEIPT {
			return invalid("call %s asked for no reply", c.Id)
		}
	} else if !origin.CanReceive() || !origin.Has(t.ReplyMethod) || t.ReplyGasLimit == 0 || t.ReplyGasLimit > origin.MaxGas {
		return invalid("call %s asked for an impossible reply", c.Id)
	}

	resolved := false
	switch c.State {
	case CallState_CALL_STATE_QUEUED, CallState_CALL_STATE_CANCELLED:
	case CallState_CALL_STATE_SUCCEEDED, CallState_CALL_STATE_FAILED, CallState_CALL_STATE_EXPIRED:
		resolved = true
	default:
		return invalid("call %s has an invalid state", c.Id)
	}
	if resolved != (c.Receipt != nil) || c.SentHeight < 0 || c.Commands == 0 || c.Command == "" {
		return invalid("call %s is inconsistent", c.Id)
	}
	wantsReply := resolved && t.ReplyMethod != ""
	delivered := c.ReplyState == ReplyState_REPLY_STATE_DELIVERED
	if wantsReply != (delivered || c.ReplyState == ReplyState_REPLY_STATE_PENDING) || !wantsReply && c.ReplyState != ReplyState_REPLY_STATE_RECEIPT ||
		delivered != (c.RepliedHeight > 0) || delivered && c.ReplyCommand == "" || !wantsReply && c.ReplyCommand != "" {
		return invalid("call %s has an inconsistent reply", c.Id)
	}
	if r := c.Receipt; r != nil {
		if _, err := pledgeway.Address("executor", r.Executor); err != nil {
			return err
		}
		if r.Call != c.Id || r.State != c.State || (r.Error == "") != (c.State == CallState_CALL_STATE_SUCCEEDED) ||
			len(r.Error) > MaxErrorBytes || len(r.Result) > int(target.MaxResultBytes) || r.GasUsed > t.GasLimit || r.Height < c.SentHeight ||
			r.Command != c.Command || c.State != CallState_CALL_STATE_SUCCEEDED && (len(r.Result) > 0 || len(r.Effects) > 0) {
			return invalid("the receipt of call %s is inconsistent", c.Id)
		}
	}
	return nil
}
