package keeper

import (
	"errors"
	"strings"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	intents "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/marketapps/types"
	operationalrisk "github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	"github.com/terra-money/core/v2/x/pledgeway/market"
	policy "github.com/terra-money/core/v2/x/policy/types"
)

// Scope is an app's scope in x/operationalrisk.
func Scope(app string) string { return operationalrisk.ScopeID(operationalrisk.TypeService, app) }

// Guard wraps a handler of x/marketexecution. It adds an app's rules to the
// intents of the app and leaves all others alone.
func (k *Keeper) Guard(name string, h expected.IntentHandler) expected.IntentHandler {
	return guard{k, name, h}
}

type guard struct {
	k     *Keeper
	name  string
	inner expected.IntentHandler
}

// Open checks a new intent against the version that its type belongs to.
func (g guard) Open(ctx sdk.Context, i intents.Intent) error {
	k := g.k
	b, bound, err := market.Lookup(ctx, k.Bindings, collections.Join(i.Doc.Type, i.Doc.TypeVersion))
	if err != nil {
		return err
	}
	if !bound {
		// An app must not slip out of its rules with a new version of a type.
		app, err := k.owner(ctx, i.Doc.Type)
		if err != nil {
			return err
		}
		if app != "" {
			return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "no version of app %s has %s version %d", app, i.Doc.Type, i.Doc.TypeVersion)
		}
		return g.inner.Open(ctx, i)
	}
	return market.Atomic(ctx, func(ctx sdk.Context) error {
		v, err := k.version(ctx, b.App, b.Version)
		if err != nil {
			return err
		}
		if reasons, err := k.stopped(ctx, v); err != nil {
			return err
		} else if len(reasons) > 0 {
			return pledgeway.WithReasons(errorsmod.Wrapf(pledgeway.ErrState, "version %d of app %s takes no new intents: %s", v.Number, v.App, strings.Join(reasons, ", ")), reasons...)
		}
		terms, err := types.ReadTerms(g.name, i.Doc)
		if err != nil {
			return err
		}
		if err := v.Release.Check(i.Doc, terms); err != nil {
			return err
		}
		if err := k.checkPolicy(ctx, v.App, types.ActionOpen, i.Doc, terms, i.Doc.Quantity); err != nil {
			return err
		}
		d, err := k.risk.Check(ctx, request(v.App, i, "open", i.Doc.Quantity))
		if err != nil {
			return err
		}
		if !d.Registered {
			return pledgeway.WithReasons(errorsmod.Wrapf(pledgeway.ErrHeld, "%s: %s", market.ReasonScopeMissing, Scope(v.App)), market.ReasonScopeMissing)
		}
		if !d.Allowed {
			return operationalrisk.Held(d.Reasons)
		}
		if err := g.inner.Open(ctx, i); err != nil {
			return err
		}
		emit(ctx, types.EventIntentOpened, v.App,
			attribute(types.AttributeVersion, number(v.Number)),
			attribute(types.AttributeIntent, i.Id),
			attribute(types.AttributeMarket, terms.Market))
		return k.OpenIntents.Set(ctx, i.Id, types.OpenIntent{IntentId: i.Id, App: v.App, Version: v.Number})
	})
}

func request(app string, i intents.Intent, fill string, amount sdkmath.Int) operationalrisk.Request {
	return operationalrisk.Request{
		Scope: Scope(app), Action: types.ActionTrade, Operation: types.ActionTrade + "/" + i.Id + "/" + fill,
		Amounts: []operationalrisk.Amount{{Measure: i.Doc.Denom, Amount: amount}},
	}
}

// checkPolicy asks about the principal alone, like x/marketexecution does,
// because whoever settles has no say in the terms.
func (k *Keeper) checkPolicy(ctx sdk.Context, app, action string, doc intents.IntentDoc, terms types.Terms, amount sdkmath.Int) error {
	d, err := k.policy.Evaluate(ctx, policy.Action{
		Scope: app, Action: action, Principal: doc.Principal, Signer: doc.Principal, Denom: doc.Denom, Amount: amount, Recipient: terms.Beneficiary,
	})
	if err != nil {
		return err
	}
	return d.Err()
}

// Fill charges the app's budgets in the write that trades. A refusal is that
// of one side only, so a batch goes on without the app's order.
func (g guard) Fill(ctx sdk.Context, i intents.Intent, req expected.FillRequest) (effects []pledgeway.EffectRef, err error) {
	k := g.k
	o, found, err := market.Lookup(ctx, k.OpenIntents, i.Id)
	if err != nil {
		return nil, err
	}
	if !found {
		return g.inner.Fill(ctx, i, req)
	}
	err = market.Atomic(ctx, func(ctx sdk.Context) error {
		terms, err := types.ReadTerms(g.name, i.Doc)
		if err != nil {
			return err
		}
		if err := k.checkPolicy(ctx, o.App, types.ActionTrade, i.Doc, terms, req.Quantity); err != nil {
			return err
		}
		charge := request(o.App, i, req.FillID, req.Quantity)
		if _, err := market.Consume(ctx, k.risk, true, charge); err != nil {
			return err
		}
		if effects, err = g.inner.Fill(ctx, i, req); err != nil {
			return err
		}
		emit(ctx, types.EventIntentTraded, o.App,
			attribute(types.AttributeOperationID, charge.Operation),
			attribute(types.AttributeVersion, number(o.Version)),
			attribute(types.AttributeIntent, i.Id),
			attribute(types.AttributeAmount, sdk.Coin{Denom: i.Doc.Denom, Amount: req.Quantity}.String()))
		return nil
	})
	if err != nil {
		return nil, err
	}
	return effects, nil
}

// Closed never refuses: no rule of an app can keep a user's funds.
func (g guard) Closed(ctx sdk.Context, i intents.Intent) error {
	return errors.Join(g.k.OpenIntents.Remove(ctx, i.Id), g.inner.Closed(ctx, i))
}
