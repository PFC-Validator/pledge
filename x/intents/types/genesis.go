package types

import (
	"bytes"

	sdkmath "cosmossdk.io/math"

	"github.com/terra-money/core/v2/x/pledgeway"
)

type typeKey struct {
	name    string
	version uint32
}

type pairKey struct{ a, b string }

// DefaultGenesis is an empty module.
func DefaultGenesis() *GenesisState { return &GenesisState{Params: DefaultParams()} }

// Validate checks every record and that the records agree with each other.
func (g GenesisState) Validate() error {
	if err := g.Params.Validate(); err != nil {
		return err
	}
	limits := Ceilings()
	published := make(map[typeKey]IntentType, len(g.Types))
	for _, t := range g.Types {
		if err := t.Validate(limits); err != nil {
			return err
		}
		if t.RegisteredHeight < 0 {
			return invalid("type %s has a negative height", t.Name)
		}
		key := typeKey{t.Name, t.Version}
		if _, ok := published[key]; ok {
			return invalid("type %s version %d appears twice", t.Name, t.Version)
		}
		published[key] = t
	}
	intents := make(map[string]Intent, len(g.Intents))
	for _, i := range g.Intents {
		if err := i.Doc.Validate(limits); err != nil {
			return err
		}
		_, id, err := i.Doc.SigningBytes()
		if err != nil {
			return err
		}
		if i.Id != id {
			return invalid("intent %.80q does not match its terms, whose ID is %s", i.Id, id)
		}
		if _, ok := intents[id]; ok {
			return invalid("intent %s appears twice", id)
		}
		t, ok := published[typeKey{i.Doc.Type, i.Doc.TypeVersion}]
		if !ok || !bytes.Equal(t.SchemaHash, i.Doc.SchemaHash) {
			return invalid("intent %s has no matching type", id)
		}
		intents[id] = i
	}
	filled, err := g.validateFills(intents)
	if err != nil {
		return err
	}
	for _, i := range g.Intents {
		used, ok := filled[i.Id]
		if !ok {
			used = sdkmath.ZeroInt()
		}
		if err := i.validateProgress(used, published[typeKey{i.Doc.Type, i.Doc.TypeVersion}].FillRule); err != nil {
			return err
		}
	}
	return g.validateNonces(intents)
}

func (g GenesisState) validateFills(intents map[string]Intent) (map[string]sdkmath.Int, error) {
	filled := make(map[string]sdkmath.Int)
	seen := make(map[pairKey]bool, len(g.Fills))
	for _, f := range g.Fills {
		if err := (FillCommand{IntentId: f.IntentId, FillId: f.FillId, Quantity: f.Quantity}).Validate(); err != nil {
			return nil, err
		}
		if _, err := pledgeway.Address("executor", f.Executor); err != nil {
			return nil, err
		}
		i, ok := intents[f.IntentId]
		if !ok {
			return nil, invalid("fill %s belongs to no intent", f.FillId)
		}
		if key := (pairKey{f.IntentId, f.FillId}); seen[key] {
			return nil, invalid("fill %s of intent %s appears twice", f.FillId, f.IntentId)
		} else {
			seen[key] = true
		}
		if !i.Doc.AllowsExecutor(f.Executor) {
			return nil, invalid("fill %s of intent %s has an executor the intent does not allow", f.FillId, f.IntentId)
		}
		if f.Height < i.OpenedHeight || !i.IsOpen() && f.Height > i.ClosedHeight {
			return nil, invalid("fill %s of intent %s is outside the intent's life", f.FillId, f.IntentId)
		}
		sum, ok := filled[f.IntentId]
		if !ok {
			sum = sdkmath.ZeroInt()
		}
		// Checked at each step, so a long list cannot overflow the sum.
		if sum = sum.Add(f.Quantity); sum.GT(i.Doc.Quantity) {
			return nil, invalid("intent %s is filled beyond its quantity", f.IntentId)
		}
		filled[f.IntentId] = sum
	}
	return filled, nil
}

// validateProgress checks the remaining quantity, state and heights against
// the quantity already filled.
func (i Intent) validateProgress(filled sdkmath.Int, rule FillRule) error {
	if i.Remaining.IsNil() || !i.Remaining.Equal(i.Doc.Quantity.Sub(filled)) {
		return invalid("intent %s: the fills and the remaining quantity do not add up", i.Id)
	}
	partly := filled.IsPositive() && i.Remaining.IsPositive()
	if partly && rule == FillRule_FILL_RULE_EXACT {
		return invalid("intent %s must be filled exactly", i.Id)
	}
	var ok bool
	switch i.State {
	case IntentState_INTENT_STATE_OPEN:
		ok = filled.IsZero()
	case IntentState_INTENT_STATE_PARTIALLY_FILLED:
		ok = partly
	case IntentState_INTENT_STATE_FILLED:
		ok = i.Remaining.IsZero()
	case IntentState_INTENT_STATE_CANCELLED, IntentState_INTENT_STATE_EXPIRED:
		ok = i.Remaining.IsPositive()
	}
	if !ok {
		return invalid("intent %s cannot be in state %s", i.Id, i.State)
	}
	if i.OpenedHeight < 0 || i.IsOpen() && i.ClosedHeight != 0 || !i.IsOpen() && i.ClosedHeight < i.OpenedHeight {
		return invalid("intent %s has inconsistent heights", i.Id)
	}
	return nil
}

// validateNonces checks that every intent has used exactly its own nonce.
func (g GenesisState) validateNonces(intents map[string]Intent) error {
	if len(g.Nonces) != len(g.Intents) {
		return invalid("%d nonces for %d intents", len(g.Nonces), len(g.Intents))
	}
	seen := make(map[pairKey]bool, len(g.Nonces))
	for _, n := range g.Nonces {
		i, ok := intents[n.IntentId]
		if !ok || i.Doc.Principal != n.Principal || i.Doc.Nonce != n.Nonce {
			return invalid("nonce %.80q does not match an intent", n.Nonce)
		}
		key := pairKey{n.Principal, n.Nonce}
		if seen[key] {
			return invalid("nonce %s of %s appears twice", n.Nonce, n.Principal)
		}
		seen[key] = true
	}
	return nil
}
