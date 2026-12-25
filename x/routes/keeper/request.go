package keeper

import (
	"bytes"
	"errors"
	"slices"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/pledgeway"
	policytypes "github.com/terra-money/core/v2/x/policy/types"
	"github.com/terra-money/core/v2/x/routes/types"
)

// OpenRequest claims a request ID for signed terms. A route without a CCTP
// leg takes the applicant's money now. The same terms again return the same
// commitment and take nothing.
func (k *Keeper) OpenRequest(ctx sdk.Context, msg *types.MsgOpenRequest) ([]byte, error) {
	t := msg.Terms
	if msg.Applicant != t.Applicant {
		return nil, errorsmod.Wrap(pledgeway.ErrUnauthorized, "the applicant has to sign the terms")
	}
	params, err := k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	if err := t.Validate(params); err != nil {
		return nil, err
	}
	commitment, err := t.Commitment(ctx.ChainID())
	if err != nil {
		return nil, err
	}
	old, err := k.GetRequest(ctx, t.Request)
	if err == nil {
		if !bytes.Equal(old.Commitment, commitment) {
			return nil, errorsmod.Wrapf(pledgeway.ErrConflict, "request %s", t.Request)
		}
		return commitment, nil
	} else if !errors.Is(err, pledgeway.ErrNotFound) {
		return nil, err
	}

	route, err := k.GetRoute(ctx, t.Route)
	if err != nil {
		return nil, err
	}
	if route.ActiveVersion != t.RouteVersion {
		return nil, errorsmod.Wrapf(pledgeway.ErrState, "route %s takes requests for version %d, not %d", route.Id, route.ActiveVersion, t.RouteVersion)
	}
	v, err := k.getVersion(ctx, route.Id, t.RouteVersion)
	if err != nil {
		return nil, err
	}
	c := v.Config
	account, err := k.GetAccount(ctx, c.Account)
	if err != nil {
		return nil, err
	}
	switch {
	case c.Closes.Reached(ctx):
		return nil, errorsmod.Wrapf(pledgeway.ErrExpired, "route %s takes no more requests", route.Id)
	case t.Deadline.Reached(ctx):
		return nil, errorsmod.Wrapf(pledgeway.ErrExpired, "request %s", t.Request)
	case t.AmountOut.GT(c.MaxAmount):
		return nil, errorsmod.Wrapf(pledgeway.ErrLimit, "route %s sends at most %s%s", route.Id, c.MaxAmount, c.Denom)
	case c.Cctp == nil && !(t.MaxFee.IsZero() && t.AmountIn.Equal(t.AmountOut)):
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "a route without a CCTP leg takes exactly what it sends, and no fee")
	}
	remote, err := c.Ibc.Remote(t.Beneficiary)
	if err != nil {
		return nil, err
	}
	applicant := sdk.MustAccAddressFromBech32(t.Applicant)
	if err := k.principal(ctx, applicant); err != nil {
		return nil, err
	}
	decision, err := k.permitted(ctx, action(types.ActionSend, route.Id, t.Applicant, t.Applicant, remote, sdk.Coin{Denom: c.Denom, Amount: t.AmountOut}, ""))
	if err != nil {
		return nil, err
	}
	if err := authorized(route, t.Applicant, decision); err != nil {
		return nil, err
	}
	if _, err := k.spendable(ctx, account.Id, c.Denom); err != nil {
		return nil, err
	}

	r := types.Request{
		Terms: t, Commitment: commitment, State: types.RequestState_REQUEST_STATE_AWAITING_MINT, Account: account.Id, Denom: c.Denom,
		Recovery: account.Recovery, Held: sdkmath.ZeroInt(), Recovered: sdkmath.ZeroInt(), OpenedHeight: ctx.BlockHeight(),
	}
	if r.Recovery == "" {
		r.Recovery = t.Applicant
	}
	// No money may enter that the rules would then not let out again.
	if _, err := k.permitted(ctx, action(types.ActionRecover, route.Id, t.Applicant, t.Applicant, sdk.MustAccAddressFromBech32(r.Recovery), sdk.Coin{Denom: c.Denom, Amount: t.AmountIn}, "")); err != nil {
		return nil, errorsmod.Wrap(err, "a refund")
	}
	return commitment, atomic(ctx, func(ctx sdk.Context) error {
		ibc := types.Leg{
			Request: t.Request, Kind: types.LegKind_LEG_KIND_IBC, State: types.LegState_LEG_STATE_WAITING,
			Amount: t.AmountOut, Holder: types.Holder_HOLDER_INTERMEDIATE,
		}
		if c.Cctp != nil {
			a, err := k.adapter(c.Cctp.Adapter)
			if err != nil {
				return err
			}
			if err := k.setLeg(ctx, types.Leg{
				Request: t.Request, Kind: types.LegKind_LEG_KIND_CCTP, State: types.LegState_LEG_STATE_WAITING,
				Adapter: a.Name(), Simulated: a.Simulated(), Amount: t.AmountIn, Holder: types.Holder_HOLDER_SOURCE,
			}); err != nil {
				return err
			}
			ibc.Index, ibc.Holder = 1, types.Holder_HOLDER_SOURCE
		} else if err := k.deposit(ctx, &r, applicant); err != nil {
			return err
		}
		if err := k.setLeg(ctx, ibc); err != nil {
			return err
		}
		if err := k.Commitments.Set(ctx, commitment, t.Request); err != nil {
			return err
		}
		if err := k.RouteRequests.Set(ctx, collections.Join(route.Id, t.Request)); err != nil {
			return err
		}
		emit(ctx, types.EventRequestOpened, t.Request,
			sdk.NewAttribute(types.AttributeRoute, route.Id),
			sdk.NewAttribute(types.AttributeApplicant, t.Applicant),
			sdk.NewAttribute(types.AttributeDenom, r.Denom),
			sdk.NewAttribute(types.AttributeAmount, t.AmountOut.String()),
			sdk.NewAttribute(types.AttributeRecipient, t.Beneficiary))
		return k.Requests.Set(ctx, t.Request, r)
	})
}

// action describes a spending to x/policy. A beneficiary on another chain is
// judged as the account here that has the same key, so that a block on a
// wallet reaches it on both chains.
func action(name, route, principal, signer string, recipient sdk.AccAddress, amount sdk.Coin, op string) policytypes.Action {
	return policytypes.Action{
		Scope: route, Action: name, Principal: principal, Signer: signer,
		Denom: amount.Denom, Amount: amount.Amount, Recipient: recipient.String(), Operation: op,
	}
}

// permitted asks x/policy without charging anything. What is held may be let
// through later. What is denied is refused now.
func (k *Keeper) permitted(ctx sdk.Context, a policytypes.Action) (policytypes.Decision, error) {
	d, err := k.policy.Evaluate(ctx, a)
	if err == nil && d.Outcome == policytypes.Outcome_OUTCOME_DENY {
		err = pledgeway.WithReasons(errorsmod.Wrap(pledgeway.ErrDenied, a.Action), d.Reasons...)
	}
	return d, err
}

// authorized makes an applicant other than the route's owner show a grant. A
// decision can allow an action merely because no rule objects.
func authorized(route types.Route, applicant string, d policytypes.Decision) error {
	if applicant != route.Owner && !d.Granted {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%s does not own route %s and has no grant", applicant, route.Id)
	}
	return nil
}

// deposit takes the applicant's money into the intermediate account.
func (k *Keeper) deposit(ctx sdk.Context, r *types.Request, from sdk.AccAddress) error {
	l, err := k.getLedger(ctx, r.Account, r.Denom)
	if err != nil {
		return err
	}
	r.State, r.Held = types.RequestState_REQUEST_STATE_READY, r.Terms.AmountIn
	l.Held = l.Held.Add(r.Held)
	if err := k.move(ctx, &l, types.Movement{
		Kind: types.MovementKind_MOVEMENT_KIND_DEPOSIT, Amount: r.Held, Request: r.Terms.Request, Evidence: types.BankEvidence(r.Terms.Request),
	}); err != nil {
		return err
	}
	return k.pay(ctx, from, types.AccountAddress(r.Account), sdk.Coin{Denom: r.Denom, Amount: r.Held})
}

// pay sends coins and requires that exactly the amount left and that all of
// it arrived. A send restriction can redirect a transfer without an error,
// and a send hook can move more.
func (k *Keeper) pay(ctx sdk.Context, from, to sdk.AccAddress, amount sdk.Coin) error {
	if err := k.bank.IsSendEnabledCoins(ctx, amount); err != nil {
		return err
	}
	if k.bank.BlockedAddr(to) {
		return errorsmod.Wrapf(sdkerrors.ErrUnauthorized, "%s is not allowed to receive funds", to)
	}
	source, target := k.bank.GetBalance(ctx, from, amount.Denom).Amount, k.bank.GetBalance(ctx, to, amount.Denom).Amount
	if err := k.bank.SendCoins(ctx, from, to, sdk.NewCoins(amount)); err != nil {
		return err
	}
	left := source.Sub(k.bank.GetBalance(ctx, from, amount.Denom).Amount)
	arrived := k.bank.GetBalance(ctx, to, amount.Denom).Amount.Sub(target)
	if !left.Equal(amount.Amount) || arrived.LT(amount.Amount) {
		return errorsmod.Wrapf(pledgeway.ErrInsufficient, "%s left %s and %s of %s reached %s", left, from, arrived, amount, to)
	}
	return nil
}

// recoverable is how much a request may pay to its recovery destination, or
// why it may pay nothing. Time never decides it: while a packet has no proven
// outcome it can still be delivered, whatever its timeout says.
func recoverable(r types.Request) (sdkmath.Int, error) {
	refuse := func(reason, format string, args ...any) (sdkmath.Int, error) {
		return sdkmath.ZeroInt(), pledgeway.WithReasons(errorsmod.Wrapf(pledgeway.ErrState, format, args...), reason)
	}
	switch r.State {
	case types.RequestState_REQUEST_STATE_AWAITING_MINT:
		return refuse(ReasonAwaitingMint, "no mint is confirmed for request %s", r.Terms.Request)
	case types.RequestState_REQUEST_STATE_IN_FLIGHT:
		return refuse(ReasonOutcomeUnknown, "the packet of request %s has no proven outcome", r.Terms.Request)
	case types.RequestState_REQUEST_STATE_STRANDED:
		return refuse(ReasonRefundUnproven, "the refund of request %s has not arrived", r.Terms.Request)
	}
	if !r.Held.IsPositive() {
		return refuse(ReasonNothingHeld, "request %s holds nothing", r.Terms.Request)
	}
	return r.Held, nil
}

// Recover pays what a request holds to the destination that was fixed when it
// was opened. After a delivery that is only what was not sent. The same
// request again returns the amount and pays nothing.
func (k *Keeper) Recover(ctx sdk.Context, msg *types.MsgRecover) (sdkmath.Int, error) {
	fail := func(err error) (sdkmath.Int, error) { return sdkmath.Int{}, err }
	j, err := k.load(ctx, msg.Request)
	if err != nil {
		return fail(err)
	}
	r := j.request
	if !slices.Contains([]string{r.Terms.Applicant, j.account.Owner}, msg.Signer) {
		return fail(errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%.80q may not recover request %s", msg.Signer, r.Terms.Request))
	}
	if r.Recovered.IsPositive() {
		return r.Recovered, nil
	}
	amount, err := recoverable(r)
	if err != nil {
		return fail(err)
	}
	return amount, atomic(ctx, func(ctx sdk.Context) error {
		l, err := k.spendable(ctx, r.Account, r.Denom)
		if err != nil {
			return err
		}
		if err := k.principal(ctx, sdk.MustAccAddressFromBech32(r.Terms.Applicant)); err != nil {
			return err
		}
		to, coin := sdk.MustAccAddressFromBech32(r.Recovery), sdk.Coin{Denom: r.Denom, Amount: amount}
		if _, err := k.policy.Authorize(ctx, action(types.ActionRecover, r.Terms.Route, r.Terms.Applicant, msg.Signer, to, coin, operation(types.ActionRecover, r))); err != nil {
			return err
		}
		for _, scope := range []string{routeScope(r.Terms.Route), accountScope(r.Account)} {
			if _, replayed, err := k.risk.AuthorizeAndConsume(ctx, riskRequest(scope, types.ActionRecover, r, coin)); err != nil {
				return err
			} else if replayed {
				return errorsmod.Wrapf(pledgeway.ErrConflict, "scope %s has the recovery of request %s already", scope, r.Terms.Request)
			}
		}

		effect := pledgeway.NewEffect(ctx, types.ModuleName, types.EffectRecovery, r.Terms.Request)
		delivered := r.State == types.RequestState_REQUEST_STATE_DELIVERED
		unsent := r.State == types.RequestState_REQUEST_STATE_READY
		r.Held, r.Recovered = sdkmath.ZeroInt(), amount
		l.Held = l.Held.Sub(amount)
		if !delivered {
			r.State = types.RequestState_REQUEST_STATE_RECOVERED
			if unsent {
				j.ibc.State, j.ibc.LastEvidence = types.LegState_LEG_STATE_CANCELLED, types.UnsentEvidence(r.Terms.Request)
			}
			j.ibc.Holder = types.Holder_HOLDER_RECOVERY
			if err := k.setLeg(ctx, j.ibc); err != nil {
				return err
			}
			if err := k.close(ctx, j, types.Receipt{
				Outcome: types.Outcome_OUTCOME_RECOVERED, Recipient: r.Recovery, Denom: r.Denom, Amount: amount,
				Evidence: j.ibc.LastEvidence, Effect: effect,
			}); err != nil {
				return err
			}
		} else {
			emit(ctx, types.EventChangeReturned, r.Terms.Request,
				sdk.NewAttribute(types.AttributeDenom, r.Denom),
				sdk.NewAttribute(types.AttributeAmount, amount.String()),
				sdk.NewAttribute(types.AttributeRecipient, r.Recovery))
		}
		if err := k.Requests.Set(ctx, r.Terms.Request, r); err != nil {
			return err
		}
		if err := k.move(ctx, &l, types.Movement{
			Kind: types.MovementKind_MOVEMENT_KIND_RECOVERY, Amount: amount, Request: r.Terms.Request, Evidence: types.BankEvidence(r.Terms.Request),
		}); err != nil {
			return err
		}
		return k.pay(ctx, types.AccountAddress(r.Account), to, coin)
	})
}

// close writes a request's one receipt.
func (k *Keeper) close(ctx sdk.Context, j job, receipt types.Receipt) error {
	t := j.request.Terms
	if has, err := k.Receipts.Has(ctx, t.Request); err != nil {
		return err
	} else if has {
		return errorsmod.Wrapf(pledgeway.ErrState, "request %s already has a receipt", t.Request)
	}
	receipt.Request, receipt.Route, receipt.RouteVersion = t.Request, t.Route, t.RouteVersion
	receipt.Simulated = j.cctp != nil && j.cctp.Simulated
	emit(ctx, types.EventRouteReconciled, t.Request,
		sdk.NewAttribute(types.AttributeRoute, t.Route),
		sdk.NewAttribute(types.AttributeOutcome, receipt.Outcome.String()),
		sdk.NewAttribute(types.AttributeDenom, receipt.Denom),
		sdk.NewAttribute(types.AttributeAmount, receipt.Amount.String()),
		sdk.NewAttribute(types.AttributeRecipient, receipt.Recipient),
		sdk.NewAttribute(types.AttributeEvidence, receipt.Evidence))
	return k.Receipts.Set(ctx, t.Request, receipt)
}
