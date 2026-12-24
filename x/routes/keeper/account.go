package keeper

import (
	"errors"
	"strconv"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/routes/types"
)

// Reason codes for spending that has to wait, and for money that cannot be
// recovered. Clients match on them, so they never change.
const (
	ReasonShortfall       = "account_shortfall"
	ReasonRouteStopped    = "route_stopped"
	ReasonOutcomeUnknown  = "outcome_unknown"
	ReasonAwaitingMint    = "awaiting_mint"
	ReasonRefundUnproven  = "refund_unproven"
	ReasonNothingHeld     = "nothing_held"
	ReasonChannelMismatch = "channel_mismatch"
)

// ownsNamespace checks who may create an object.
func (k *Keeper) ownsNamespace(ctx sdk.Context, owner, id string) (sdk.AccAddress, error) {
	namespace := pledgeway.Namespace(id)
	want, err := k.policy.NamespaceOwner(ctx, namespace)
	if err != nil {
		return nil, err
	}
	if want.String() != owner {
		return nil, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%s does not own namespace %s", owner, namespace)
	}
	return want, nil
}

// CreateAccount opens an intermediate account. The same request again changes
// nothing.
func (k *Keeper) CreateAccount(ctx sdk.Context, msg *types.MsgCreateAccount) (types.Account, error) {
	fail := func(err error) (types.Account, error) { return types.Account{}, err }
	params, err := k.Params.Get(ctx)
	if err != nil {
		return fail(err)
	}
	address := types.AccountAddress(msg.Id)
	a := types.Account{
		Id: msg.Id, Owner: msg.Owner, Address: address.String(), Denoms: msg.Denoms, Recovery: msg.Recovery, CreatedHeight: ctx.BlockHeight(),
	}
	if err := a.Validate(params); err != nil {
		return fail(err)
	}
	if a.Recovery != "" && k.bank.BlockedAddr(sdk.MustAccAddressFromBech32(a.Recovery)) {
		return fail(errorsmod.Wrapf(sdkerrors.ErrUnauthorized, "%s is not allowed to receive funds", a.Recovery))
	}
	if _, err := k.ownsNamespace(ctx, a.Owner, a.Id); err != nil {
		return fail(err)
	}
	old, err := k.GetAccount(ctx, a.Id)
	if err == nil && !old.SameTerms(a) {
		return fail(errorsmod.Wrapf(pledgeway.ErrConflict, "account %s", a.Id))
	}
	if err == nil || !errors.Is(err, pledgeway.ErrNotFound) {
		return old, err
	}
	return a, atomic(ctx, func(ctx sdk.Context) error {
		for _, denom := range a.Denoms {
			// Anyone can send to the address before the account exists. A mint
			// that came early is credited when it is confirmed.
			minted, err := k.unconfirmed(ctx, a.Address, denom)
			if err != nil {
				return err
			}
			opening := sdkmath.MaxInt(k.bank.GetBalance(ctx, address, denom).Amount.Sub(minted), sdkmath.ZeroInt())
			if err := k.setLedger(ctx, types.NewLedger(a.Id, denom, opening)); err != nil {
				return err
			}
		}
		emit(ctx, types.EventAccountCreated, a.Id, sdk.NewAttribute(types.AttributeOwner, a.Owner))
		return k.Accounts.Set(ctx, a.Id, a)
	})
}

// move appends a movement to the ledger, which the caller has changed.
func (k *Keeper) move(ctx sdk.Context, l *types.Ledger, m types.Movement) error {
	l.Movements++
	m.Account, m.Denom, m.Sequence, m.Height = l.Account, l.Denom, l.Movements, ctx.BlockHeight()
	if m.Credit() {
		l.Credited = l.Credited.Add(m.Amount)
	} else {
		l.Debited = l.Debited.Add(m.Amount)
	}
	if l.Expected().IsNegative() || l.Held.IsNegative() || l.InFlight.IsNegative() {
		return errorsmod.Wrapf(pledgeway.ErrInsufficient, "account %s has no %s%s to move", l.Account, m.Amount, l.Denom)
	}
	if err := k.Movements.Set(ctx, collections.Join3(l.Account, l.Denom, m.Sequence), m); err != nil {
		return err
	}
	return k.setLedger(ctx, *l)
}

// measure compares the account's balance with its ledger as they are now. A
// mint that nobody has confirmed is expected too, or it would hide a loss.
func (k *Keeper) measure(ctx sdk.Context, l types.Ledger) (types.Sample, error) {
	address := types.AccountAddress(l.Account)
	minted, err := k.unconfirmed(ctx, address.String(), l.Denom)
	return types.Sample{
		Account: l.Account, Denom: l.Denom, Height: ctx.BlockHeight(),
		Balance:  k.bank.GetBalance(ctx, address, l.Denom).Amount,
		Expected: l.Expected().Add(minted), Unconfirmed: minted, Movements: l.Movements,
	}, err
}

// spendable refuses while money is missing from the account, whether or not
// an incident has been recorded yet. Every route that draws on the account
// comes through here, for a queued request as for a direct one.
func (k *Keeper) spendable(ctx sdk.Context, account, denom string) (types.Ledger, error) {
	l, err := k.getLedger(ctx, account, denom)
	if err != nil {
		return l, err
	}
	if l.Incident != 0 {
		return l, pledgeway.WithReasons(errorsmod.Wrapf(pledgeway.ErrHeld, "incident %d pauses %s of account %s", l.Incident, denom, account), ReasonShortfall)
	}
	now, err := k.measure(ctx, l)
	if err != nil {
		return l, err
	}
	if missing := now.Missing(); missing.IsPositive() {
		return l, pledgeway.WithReasons(errorsmod.Wrapf(pledgeway.ErrHeld, "account %s is short of %s%s", account, missing, denom), ReasonShortfall)
	}
	return l, nil
}

// ObserveBalance takes a sample of one asset and pauses its spending if money
// is missing. A second sample at one height replaces the first.
func (k *Keeper) ObserveBalance(ctx sdk.Context, msg *types.MsgObserveBalance) (types.Sample, uint64, error) {
	if _, err := pledgeway.Address("signer", msg.Signer); err != nil {
		return types.Sample{}, 0, err
	}
	l, err := k.getLedger(ctx, msg.Account, msg.Denom)
	if err != nil {
		return types.Sample{}, 0, err
	}
	s, err := k.measure(ctx, l)
	if err != nil {
		return types.Sample{}, 0, err
	}
	err = atomic(ctx, func(ctx sdk.Context) error {
		if err := k.record(ctx, &l, s); err != nil {
			return err
		}
		if err := k.report(ctx, &l, s); err != nil {
			return err
		}
		return k.setLedger(ctx, l)
	})
	return s, l.Incident, err
}

// record stores a sample and opens or widens an incident when it shows money
// missing. The caller stores the ledger.
func (k *Keeper) record(ctx sdk.Context, l *types.Ledger, s types.Sample) error {
	if err := k.keep(ctx, s); err != nil {
		return err
	}
	missing := s.Missing()
	if !missing.IsPositive() {
		return nil
	}
	if l.Incident == 0 {
		id, err := k.NextIncident.Next(ctx)
		if err != nil {
			return err
		}
		l.Incident = id + 1
		if err := k.Incidents.Set(ctx, l.Incident, types.Incident{
			Id: l.Incident, Account: l.Account, Denom: l.Denom, State: types.IncidentState_INCIDENT_STATE_OPEN,
			Shortfall: missing, Explained: sdkmath.ZeroInt(), Opened: s,
		}); err != nil {
			return err
		}
	} else {
		i, err := k.Incidents.Get(ctx, l.Incident)
		if err != nil {
			return err
		}
		total := i.Explained.Add(missing)
		if total.LTE(i.Shortfall) {
			return nil
		}
		i.Shortfall = total
		if err := k.Incidents.Set(ctx, i.Id, i); err != nil {
			return err
		}
	}
	emit(ctx, types.EventSpendingPaused, l.Account,
		sdk.NewAttribute(types.AttributeDenom, l.Denom),
		sdk.NewAttribute(types.AttributeAmount, missing.String()),
		sdk.NewAttribute(types.AttributeIncident, strconv.FormatUint(l.Incident, 10)))
	return nil
}

// keep stores a sample and drops the oldest beyond the limit.
func (k *Keeper) keep(ctx sdk.Context, s types.Sample) error {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	if err := k.Samples.Set(ctx, collections.Join3(s.Account, s.Denom, uint64(s.Height)), s); err != nil {
		return err
	}
	it, err := k.Samples.Iterate(ctx, collections.NewSuperPrefixedTripleRange[string, string, uint64](s.Account, s.Denom))
	if err != nil {
		return err
	}
	keys, err := it.Keys()
	if err != nil {
		return err
	}
	for len(keys) > int(params.MaxSamples) {
		if err := k.Samples.Remove(ctx, keys[0]); err != nil {
			return err
		}
		keys = keys[1:]
	}
	return nil
}

// Correct records a movement that no request explains.
func (k *Keeper) Correct(ctx sdk.Context, msg *types.MsgCorrect) (*types.MsgCorrectResponse, error) {
	m := types.Movement{Kind: msg.Kind, Amount: msg.Amount, Evidence: msg.Reference}
	if !m.Correction() {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "kind must be a correction")
	}
	if err := types.ValidateAmount(msg.Amount); err != nil {
		return nil, err
	}
	if err := types.ValidateText("reference", msg.Reference, true); err != nil {
		return nil, err
	}
	account, err := k.GetAccount(ctx, msg.Account)
	if err != nil {
		return nil, err
	}
	if msg.Owner != account.Owner {
		return nil, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%.80q does not own account %s", msg.Owner, account.Id)
	}
	res := new(types.MsgCorrectResponse)
	return res, atomic(ctx, func(ctx sdk.Context) error {
		return k.Operations.Once(ctx, msg.Owner, msg.OperationId, msg, res, func() error {
			l, err := k.getLedger(ctx, account.Id, msg.Denom)
			if err != nil {
				return err
			}
			m.Incident = l.Incident
			if m.Credit() {
				now, err := k.measure(ctx, l)
				if err != nil {
					return err
				}
				if surplus := now.Unexplained(); m.Amount.GT(surplus) {
					return errorsmod.Wrapf(pledgeway.ErrInsufficient, "only %s%s in account %s is unexplained", surplus, l.Denom, account.Id)
				}
			} else if err := k.explain(ctx, l.Incident, m.Amount); err != nil {
				return err
			}
			if err := k.move(ctx, &l, m); err != nil {
				return err
			}
			res.Movement = l.Movements
			emit(ctx, types.EventCorrected, account.Id,
				sdk.NewAttribute(types.AttributeOperationID, msg.OperationId),
				sdk.NewAttribute(types.AttributeState, msg.Kind.String()),
				sdk.NewAttribute(types.AttributeDenom, l.Denom),
				sdk.NewAttribute(types.AttributeAmount, m.Amount.String()),
				sdk.NewAttribute(types.AttributeIncident, strconv.FormatUint(l.Incident, 10)),
				sdk.NewAttribute(types.AttributeEvidence, m.Evidence))
			return nil
		})
	})
}

// explain counts a debit towards an incident.
func (k *Keeper) explain(ctx sdk.Context, incident uint64, amount sdkmath.Int) error {
	if incident == 0 {
		return errorsmod.Wrap(pledgeway.ErrState, "a debit is recorded for an open incident only")
	}
	i, err := k.Incidents.Get(ctx, incident)
	if err != nil {
		return err
	}
	i.Explained = i.Explained.Add(amount)
	if i.Explained.GT(i.Shortfall) {
		return errorsmod.Wrapf(pledgeway.ErrInsufficient, "incident %d is about %s%s in all", i.Id, i.Shortfall, i.Denom)
	}
	return k.Incidents.Set(ctx, i.Id, i)
}

// Resume ends an incident. The records have to explain all of the shortfall,
// and a sample taken after the last of them has to show that the money is
// there. Resuming again with the same sample changes nothing.
func (k *Keeper) Resume(ctx sdk.Context, msg *types.MsgResume) error {
	if err := types.ValidateText("reason", msg.Reason, true); err != nil {
		return err
	}
	i, err := k.Incidents.Get(ctx, msg.Incident)
	if err != nil {
		return found(err, "incident", msg.Incident)
	}
	account, err := k.GetAccount(ctx, i.Account)
	if err != nil {
		return err
	}
	if msg.Owner != account.Owner {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%.80q does not own account %s", msg.Owner, account.Id)
	}
	if !i.Open() {
		if i.Resolved.Height == msg.SampleHeight && i.Note == msg.Reason {
			return nil
		}
		return errorsmod.Wrapf(pledgeway.ErrState, "incident %d was resolved with the sample of height %d", i.Id, i.Resolved.Height)
	}
	if msg.SampleHeight <= 0 {
		return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "a sample has a height")
	}
	s, err := k.Samples.Get(ctx, collections.Join3(i.Account, i.Denom, uint64(msg.SampleHeight)))
	if err != nil {
		return found(err, "sample of height", msg.SampleHeight)
	}
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	l, err := k.getLedger(ctx, i.Account, i.Denom)
	if err != nil {
		return err
	}
	now, err := k.measure(ctx, l)
	if err != nil {
		return err
	}
	switch {
	case s.Height <= i.Opened.Height || s.Movements != l.Movements || uint64(ctx.BlockHeight()-s.Height) > params.MaxSampleAgeBlocks:
		return errorsmod.Wrapf(pledgeway.ErrState, "the sample of height %d is stale", s.Height)
	case i.Explained.LT(i.Shortfall):
		return errorsmod.Wrapf(pledgeway.ErrState, "the records explain %s of the %s%s missing", i.Explained, i.Shortfall, i.Denom)
	case s.Missing().IsPositive() || now.Missing().IsPositive():
		return errorsmod.Wrapf(pledgeway.ErrInsufficient, "account %s is still short of %s", i.Account, i.Denom)
	case l.Held.GT(l.Expected()):
		// Writing the loss off is not enough while requests are owed the money.
		return errorsmod.Wrapf(pledgeway.ErrInsufficient, "account %s owes its requests %s%s and has %s", i.Account, l.Held, i.Denom, l.Expected())
	}
	return atomic(ctx, func(ctx sdk.Context) error {
		i.State, i.Resolved, i.ResolvedHeight, i.Note = types.IncidentState_INCIDENT_STATE_RESOLVED, &s, ctx.BlockHeight(), msg.Reason
		if err := k.Incidents.Set(ctx, i.Id, i); err != nil {
			return err
		}
		l.Incident = 0
		if err := k.setLedger(ctx, l); err != nil {
			return err
		}
		emit(ctx, types.EventSpendingResumed, i.Account,
			sdk.NewAttribute(types.AttributeDenom, i.Denom),
			sdk.NewAttribute(types.AttributeIncident, strconv.FormatUint(i.Id, 10)))
		return k.reconcileRisk(ctx, s)
	})
}

// EndBlocker compares balances with their ledgers, some in each block and all
// of them in turn. It never stops the chain over one account.
func (k *Keeper) EndBlocker(ctx sdk.Context) error {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	last, err := k.Checked.Get(ctx)
	if err != nil && !errors.Is(err, collections.ErrNotFound) {
		return err
	}
	var rest collections.Ranger[pairKey]
	if last.Account != "" {
		rest = new(collections.Range[pairKey]).StartExclusive(collections.Join(last.Account, last.Denom))
	}
	var due []types.Ledger
	last = types.LedgerKey{}
	if err := k.Ledgers.Walk(ctx, rest, func(_ pairKey, l types.Ledger) (bool, error) {
		due = append(due, l)
		if len(due) < int(params.ChecksPerBlock) {
			return false, nil
		}
		last = types.LedgerKey{Account: l.Account, Denom: l.Denom}
		return true, nil
	}); err != nil {
		return err
	}
	if last.Account == "" {
		err = k.Checked.Remove(ctx)
	} else {
		err = k.Checked.Set(ctx, last)
	}
	if err != nil {
		return err
	}
	for _, l := range due {
		s, err := k.measure(ctx, l)
		if err != nil {
			return err
		}
		if !s.Missing().IsPositive() {
			continue
		}
		if l.Incident != 0 {
			i, err := k.Incidents.Get(ctx, l.Incident)
			if err != nil {
				return err
			}
			if i.Explained.Add(s.Missing()).LTE(i.Shortfall) {
				continue
			}
		}
		if err := k.record(ctx, &l, s); err != nil {
			return err
		}
		if err := k.report(ctx, &l, s); err != nil {
			return err
		}
		if err := k.setLedger(ctx, l); err != nil {
			return err
		}
	}
	return nil
}
