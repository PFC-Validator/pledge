package types

import (
	"slices"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	intents "github.com/terra-money/core/v2/x/intents/types"
	marketexecution "github.com/terra-money/core/v2/x/marketexecution/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

func invalid(format string, args ...any) error {
	return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, format, args...)
}

func checkText(field, text string, p Params) error {
	if text == "" || len(text) > int(p.MaxTextLength) {
		return invalid("%s must be 1 to %d bytes", field, p.MaxTextLength)
	}
	return nil
}

func checkSum(field string, sum []byte) error {
	if len(sum) != 32 {
		return invalid("%s is a SHA-256 of 32 bytes", field)
	}
	return nil
}

// each checks a list's length and every entry, and refuses a repeated key.
func each[T any, K comparable](name string, list []T, p Params, key func(T) K, check func(T) error) error {
	if len(list) > int(p.MaxListLength) {
		return errorsmod.Wrapf(pledgeway.ErrLimit, "a version has at most %d %s", p.MaxListLength, name)
	}
	seen := make(map[K]bool, len(list))
	for _, v := range list {
		if err := check(v); err != nil {
			return errorsmod.Wrap(err, name)
		}
		if seen[key(v)] {
			return invalid("%s has %v twice", name, key(v))
		}
		seen[key(v)] = true
	}
	return nil
}

func itself[T any](v T) T { return v }

// Validate checks a release's form. app is the ID of its app.
func (r Release) Validate(app string, p Params) error {
	if err := checkText("template", r.Template, p); err != nil {
		return err
	}
	if err := checkText("template_version", r.TemplateVersion, p); err != nil {
		return err
	}
	if len(r.Intents) == 0 || len(r.Markets) == 0 || len(r.Limits) == 0 {
		return invalid("a version needs intents, markets and limits")
	}
	total := uint64(0)
	for _, err := range []error{
		each("schemas", r.Schemas, p, func(s Schema) string { return s.Name }, func(s Schema) error {
			if err := checkText("name", s.Name, p); err != nil {
				return err
			}
			return checkSum("sha256", s.Sha256)
		}),
		each("contracts", r.Contracts, p, func(c Contract) string { return c.Address }, func(c Contract) error {
			if _, err := pledgeway.Address("address", c.Address); err != nil {
				return err
			}
			return checkSum("checksum", c.Checksum)
		}),
		each("intents", r.Intents, p, itself, func(i IntentRef) error {
			namespace, _, err := pledgeway.ParseRef(i.Type, p.MaxIdLength)
			if err != nil {
				return err
			}
			// A type of someone else would put their users under these rules.
			if namespace != pledgeway.Namespace(app) {
				return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "type %s is not in the namespace of %s", i.Type, app)
			}
			if i.Version == 0 {
				return invalid("type %s needs a version", i.Type)
			}
			return nil
		}),
		each("markets", r.Markets, p, itself, func(m string) error {
			if m == marketexecution.QuoteMarket {
				return nil
			}
			_, _, err := pledgeway.ParseRef(m, p.MaxIdLength)
			return err
		}),
		each("limits", r.Limits, p, func(l Limit) string { return l.Denom }, func(l Limit) error {
			if err := sdk.ValidateDenom(l.Denom); err != nil {
				return invalid("%v", err)
			}
			if l.MaxAmount.IsNil() || !l.MaxAmount.IsPositive() || l.MaxAmount.GT(MaxAmount) {
				return invalid("the limit of %s must be positive and at most 2^128", l.Denom)
			}
			return nil
		}),
		each("fees", r.Fees, p, func(f Fee) string { return f.Recipient }, func(f Fee) error {
			if f.Bps == 0 {
				return invalid("a fee needs a rate")
			}
			total += uint64(f.Bps)
			_, err := pledgeway.Address("recipient", f.Recipient)
			return err
		}),
	} {
		if err != nil {
			return err
		}
	}
	if total > uint64(p.MaxFeeBps) {
		return errorsmod.Wrapf(pledgeway.ErrLimit, "an app's fees are at most %d basis points", p.MaxFeeBps)
	}
	if total > 0 && !slices.Contains(r.Markets, marketexecution.QuoteMarket) {
		return invalid("only quoted trades can pay an app's fees, and the version has no %q market", marketexecution.QuoteMarket)
	}
	return nil
}

// Limit returns the version's limit for a denom.
func (r Release) Limit(denom string) (Limit, bool) {
	i := slices.IndexFunc(r.Limits, func(l Limit) bool { return l.Denom == denom })
	if i < 0 {
		return Limit{}, false
	}
	return r.Limits[i], true
}

// Terms is what a version's rules look at in an intent.
type Terms struct {
	Market string
	// Receives is the denom that comes back. It is empty for an order, whose
	// market fixes both denoms.
	Receives string
	// Fees are the app's fees that the user signed.
	Fees []marketexecution.OutputFee
	// Charged tells that this kind of intent pays the app's fees.
	Charged     bool
	Beneficiary string
}

// ReadTerms decodes an intent for one of the handlers of x/marketexecution.
func ReadTerms(handler string, doc intents.IntentDoc) (Terms, error) {
	switch handler {
	case expected.HandlerOrder:
		o, err := marketexecution.DecodeOrder(doc)
		return Terms{Market: o.Market, Beneficiary: o.Beneficiary}, err
	case expected.HandlerQuote:
		q, err := marketexecution.CheckQuote(doc, marketexecution.Ceilings())
		return Terms{Market: marketexecution.QuoteMarket, Receives: q.Input.Denom, Beneficiary: q.Beneficiary}, err
	case expected.HandlerAccept:
		a, err := marketexecution.CheckAccept(doc, marketexecution.Ceilings())
		return Terms{Market: marketexecution.QuoteMarket, Receives: a.OutputDenom, Fees: a.OutputFees, Charged: true, Beneficiary: a.Beneficiary}, err
	}
	return Terms{}, errorsmod.Wrapf(pledgeway.ErrNotAllowed, "handler %s does not trade", handler)
}

// Check compares an intent with the version's rules.
func (r Release) Check(doc intents.IntentDoc, t Terms) error {
	if !slices.Contains(r.Markets, t.Market) {
		return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "the version does not trade in market %s", t.Market)
	}
	limit, ok := r.Limit(doc.Denom)
	if !ok {
		return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "the version does not trade %s", doc.Denom)
	}
	if doc.Quantity.IsNil() || doc.Quantity.GT(limit.MaxAmount) {
		return errorsmod.Wrapf(pledgeway.ErrLimit, "an intent of the version authorizes at most %s%s", limit.MaxAmount, limit.Denom)
	}
	if t.Receives != "" {
		if _, ok := r.Limit(t.Receives); !ok {
			return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "the version does not trade %s", t.Receives)
		}
	}
	if t.Charged && !slices.EqualFunc(r.Fees, t.Fees, func(f Fee, s marketexecution.OutputFee) bool {
		return f.Recipient == s.Recipient && f.Bps == s.Bps
	}) {
		return errorsmod.Wrap(pledgeway.ErrNotAllowed, "the output fees are not exactly the ones of the version")
	}
	return nil
}
