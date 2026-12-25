package types

import (
	sdkmath "cosmossdk.io/math"

	intents "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

type chargeKey struct{ payee, id string }

// DefaultGenesis is an empty module.
func DefaultGenesis() *GenesisState { return &GenesisState{Params: DefaultParams()} }

// Validate checks every record and that the records agree with each other.
func (g GenesisState) Validate() error {
	if err := g.Params.Validate(); err != nil {
		return err
	}
	keys := make(map[string]bool, len(g.OfferKeys))
	for _, k := range g.OfferKeys {
		if err := k.Validate(); err != nil {
			return err
		}
		if keys[k.Payee] {
			return invalid("%s has two offer keys", k.Payee)
		}
		keys[k.Payee] = true
	}
	used := make(map[string]bool, len(g.Payments)+len(g.OpenAuthorizations))
	once := func(authorization string) error {
		if err := intents.ValidateIntentID(authorization); err != nil {
			return err
		}
		if used[authorization] {
			return invalid("authorization %s appears twice", authorization)
		}
		used[authorization] = true
		return nil
	}
	payments := make(map[chargeKey]Payment, len(g.Payments))
	for _, p := range g.Payments {
		if err := p.validate(); err != nil {
			return err
		}
		if err := once(p.Authorization); err != nil {
			return err
		}
		key := chargeKey{p.Charge.Payee, p.Charge.Id}
		if _, ok := payments[key]; ok {
			return invalid("charge %s was paid twice", p.Charge.Ref())
		}
		payments[key] = p
	}
	for _, o := range g.OpenAuthorizations {
		if err := once(o.Authorization); err != nil {
			return err
		}
		if _, err := pledgeway.Address("payee", o.Payee); err != nil {
			return err
		}
		if err := pledgeway.ValidateID(o.ChargeId, Ceilings().MaxIdLength); err != nil {
			return err
		}
		if o.Reservation == "" {
			return invalid("authorization %s names no reservation", o.Authorization)
		}
	}
	return g.validateRefunds(payments)
}

func (p Payment) validate() error {
	if err := p.Charge.Validate(Ceilings()); err != nil {
		return err
	}
	if _, err := pledgeway.Address("payer", p.Payer); err != nil {
		return err
	}
	if _, err := pledgeway.Address("settled_by", p.SettledBy); err != nil {
		return err
	}
	if p.Effect.Module == "" || p.Effect.Id == "" || p.Effect.Height < 0 || p.SettledUnixTime < 0 {
		return invalid("the payment of charge %s has no effect", p.Charge.Ref())
	}
	return nil
}

func (g GenesisState) validateRefunds(payments map[chargeKey]Payment) error {
	refunded := map[chargeKey]sdkmath.Int{}
	for _, p := range g.Payments {
		if p.Charge.RefundOf == "" {
			continue
		}
		key := chargeKey{p.Payer, p.Charge.RefundOf}
		original, ok := payments[key]
		if !ok {
			return invalid("refund %s has no original payment", p.Charge.Ref())
		}
		sum, ok := refunded[key]
		if !ok {
			sum = sdkmath.ZeroInt()
		}
		if err := original.CheckRefund(p.Payer, p.Charge, sum); err != nil {
			return err
		}
		refunded[key] = sum.Add(p.Charge.Amount)
	}
	return nil
}

// CheckRefund checks that payer may refund c from this payment, of which
// refunded already went back.
func (p Payment) CheckRefund(payer string, c Charge, refunded sdkmath.Int) error {
	switch {
	case p.Charge.RefundOf != "":
		return invalid("charge %s is itself a refund", p.Charge.Ref())
	case p.Charge.Payee != payer || p.Payer != c.Payee:
		return invalid("a refund goes from the payee of charge %s to its payer", p.Charge.Ref())
	case p.Charge.Denom != c.Denom:
		return invalid("charge %s was paid in %s", p.Charge.Ref(), p.Charge.Denom)
	case refunded.Add(c.Amount).GT(p.Charge.Amount):
		return invalid("%s of the %s of charge %s was refunded already", refunded, p.Charge.Amount, p.Charge.Ref())
	}
	return nil
}
