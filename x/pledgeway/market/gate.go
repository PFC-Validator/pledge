package market

import (
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	operationalrisk "github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	policytypes "github.com/terra-money/core/v2/x/policy/types"
)

// ReasonScopeMissing means that nobody registered an object's scope in
// x/operationalrisk, so nothing could stop or limit what was asked.
const ReasonScopeMissing = "risk_scope_missing"

// Payout asks the chain's own rules about paying someone what is already
// theirs. The rules of the object's namespace are left out, because its owner
// must not be able to keep other people's funds.
func Payout(ctx sdk.Context, policy expected.Policy, action, owner, signer string, amount sdk.Coin) error {
	if amount.Amount.IsZero() {
		return nil
	}
	d, err := policy.Evaluate(ctx, policytypes.Action{
		Scope: pledgeway.ChainScope, Action: action, Principal: owner, Signer: signer,
		Denom: amount.Denom, Amount: amount.Amount, Recipient: owner,
	})
	if err != nil {
		return err
	}
	return d.Err()
}

// Consume checks an effect against its scope and charges its budgets. With
// needed, a scope that nobody registered refuses instead of allowing all.
func Consume(ctx sdk.Context, risk expected.OperationalRisk, needed bool, req operationalrisk.Request) (operationalrisk.Operation, error) {
	op, replayed, err := risk.AuthorizeAndConsume(ctx, req)
	switch {
	case err != nil:
		return op, err
	case replayed:
		return op, errorsmod.Wrapf(pledgeway.ErrConflict, "operation %s of scope %s happened before", req.Operation, req.Scope)
	case needed && op.Operation == "":
		return op, pledgeway.WithReasons(errorsmod.Wrapf(pledgeway.ErrHeld, "%s: %s", ReasonScopeMissing, req.Scope), ReasonScopeMissing)
	}
	return op, nil
}
