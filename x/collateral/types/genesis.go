package types

import (
	"slices"

	sdkmath "cosmossdk.io/math"

	"github.com/terra-money/core/v2/x/pledgeway"
)

type pair struct{ a, b string }

// sums adds amounts under a key.
type sums map[pair]sdkmath.Int

func (s sums) get(a, b string) sdkmath.Int {
	if v, ok := s[pair{a, b}]; ok {
		return v
	}
	return sdkmath.ZeroInt()
}

// add refuses a sum beyond any that the module could have reached, so that a
// long list cannot overflow.
func (s sums) add(a, b string, amount sdkmath.Int) error {
	total := s.get(a, b).Add(amount)
	if total.BigInt().BitLen() > 192 {
		return invalid("the amounts of %s %s are out of range", a, b)
	}
	s[pair{a, b}] = total
	return nil
}

// DefaultGenesis is an empty module.
func DefaultGenesis() *GenesisState { return &GenesisState{Params: DefaultParams()} }

// Validate checks every record and that the records agree with each other.
func (g GenesisState) Validate() error {
	if err := g.Params.Validate(); err != nil {
		return err
	}
	vaults := make(map[string]Vault, len(g.Vaults))
	for _, v := range g.Vaults {
		// A denom may have been taken off the list since.
		limits := Ceilings()
		limits.HoldDenoms = v.Denoms
		if err := v.Validate(limits); err != nil {
			return err
		}
		if _, ok := vaults[v.Id]; ok || v.CreatedHeight < 0 {
			return invalid("vault %s appears twice or has a negative height", v.Id)
		}
		vaults[v.Id] = v
	}
	reservations := make(map[string]Reservation, len(g.Reservations))
	for _, r := range g.Reservations {
		v, ok := vaults[r.Vault]
		if !ok {
			return invalid("reservation %.80q belongs to no vault", r.Id)
		}
		if err := r.Validate(Ceilings(), v); err != nil {
			return err
		}
		if _, ok := reservations[r.Id]; ok {
			return invalid("reservation %s appears twice", r.Id)
		}
		reservations[r.Id] = r
	}
	paid, err := g.validateReceipts(reservations)
	if err != nil {
		return err
	}
	if err := g.validateClaims(reservations); err != nil {
		return err
	}
	if err := g.validateDispositions(reservations, paid); err != nil {
		return err
	}
	if err := g.validateLedgers(vaults); err != nil {
		return err
	}
	return g.validateOperations()
}

// validateReceipts returns the amount paid from each reservation.
func (g GenesisState) validateReceipts(reservations map[string]Reservation) (sums, error) {
	paid := make(sums)
	seen := make(map[pair]bool, len(g.Receipts))
	for _, c := range g.Receipts {
		r, ok := reservations[c.Reservation]
		if !ok {
			return nil, invalid("receipt %.80q belongs to no reservation", c.Operation)
		}
		if err := pledgeway.ValidateID(c.Operation, MaxOperationLength); err != nil {
			return nil, err
		}
		if err := ValidateAmount(c.Amount); err != nil {
			return nil, err
		}
		if _, err := pledgeway.Address("principal", c.Principal); err != nil {
			return nil, err
		}
		id := PaymentID(c.Reservation, c.Operation)
		if seen[pair{c.Reservation, c.Operation}] {
			return nil, invalid("receipt %s appears twice", id)
		}
		seen[pair{c.Reservation, c.Operation}] = true
		if c.Recipient != r.Beneficiary || c.Denom != r.Denom {
			return nil, invalid("receipt %s differs from its reservation", id)
		}
		if e := c.Effect; e.Module != ModuleName || e.Kind != EffectPayment || e.Id != id || e.Height < r.CreatedHeight {
			return nil, invalid("receipt %s has the wrong effect", id)
		}
		if err := paid.add(c.Reservation, "", c.Amount); err != nil {
			return nil, err
		}
	}
	return paid, nil
}

// validateClaims checks that open claims can all be paid, and that the paid
// claims and the receipts of guarantees match one to one.
func (g GenesisState) validateClaims(reservations map[string]Reservation) error {
	open, paid := make(sums), make(map[pair]sdkmath.Int)
	seen := make(map[pair]bool, len(g.Claims))
	for _, c := range g.Claims {
		r, ok := reservations[c.Reservation]
		if !ok || r.Handler != GuaranteeHandler {
			return invalid("claim %.80q belongs to no guarantee", c.ClaimId)
		}
		if err := pledgeway.ValidateID(c.ClaimId, Ceilings().MaxIdLength); err != nil {
			return err
		}
		if err := ValidateAmount(c.Amount); err != nil {
			return err
		}
		if err := ValidateReason(c.Reason); err != nil {
			return err
		}
		id, key := PaymentID(c.Reservation, c.ClaimId), pair{c.Reservation, c.ClaimId}
		if seen[key] {
			return invalid("claim %s appears twice", id)
		}
		seen[key] = true
		isOpen := c.State == ClaimState_CLAIM_STATE_OPEN
		if c.OpenedHeight < 0 || isOpen && c.ClosedHeight != 0 || !isOpen && c.ClosedHeight < c.OpenedHeight {
			return invalid("claim %s has inconsistent heights", id)
		}
		switch c.State {
		case ClaimState_CLAIM_STATE_OPEN:
			if !r.IsActive() || r.Remaining.IsNil() || !r.Payable(c.Amount, open.get(r.Id, "")) {
				return invalid("open claim %s is not covered by its reservation", id)
			}
			if err := open.add(r.Id, "", c.Amount); err != nil {
				return err
			}
		case ClaimState_CLAIM_STATE_PAID:
			paid[key] = c.Amount
		case ClaimState_CLAIM_STATE_WITHDRAWN, ClaimState_CLAIM_STATE_REJECTED:
		default:
			return invalid("claim %s has no known state", id)
		}
	}
	matched := 0
	for _, c := range g.Receipts {
		if reservations[c.Reservation].Handler != GuaranteeHandler {
			continue
		}
		amount, ok := paid[pair{c.Reservation, c.Operation}]
		if !ok || !amount.Equal(c.Amount) {
			return invalid("receipt %s matches no paid claim", PaymentID(c.Reservation, c.Operation))
		}
		matched++
	}
	if matched != len(paid) {
		return invalid("%d claims are paid but %d have receipts", len(paid), matched)
	}
	return nil
}

// validateDispositions checks that each reservation is either active or closed
// in exactly one way that its receipts bear out.
func (g GenesisState) validateDispositions(reservations map[string]Reservation, paid sums) error {
	replacements := make(map[string]bool)
	for _, r := range g.Reservations {
		spent := paid.get(r.Id, "")
		if r.Remaining.IsNil() || spent.IsPositive() && !r.AllowPartial && !spent.Equal(r.Amount) {
			return invalid("reservation %s has an unset remainder or was partly paid", r.Id)
		}
		var ok bool
		switch r.State {
		case ReservationState_RESERVATION_STATE_ACTIVE:
			ok = r.Remaining.IsPositive() && r.Remaining.Equal(r.Amount.Sub(spent)) && r.ClosedHeight == 0
		case ReservationState_RESERVATION_STATE_CONSUMED:
			ok = r.Remaining.IsZero() && spent.Equal(r.Amount)
		case ReservationState_RESERVATION_STATE_RELEASED, ReservationState_RESERVATION_STATE_EXPIRED,
			ReservationState_RESERVATION_STATE_REPLACED:
			ok = r.Remaining.IsZero() && spent.LT(r.Amount)
		}
		if !ok || r.CreatedHeight < 0 || !r.IsActive() && r.ClosedHeight < r.CreatedHeight {
			return invalid("reservation %s cannot be in state %s with these amounts and heights", r.Id, r.State)
		}
		if replaced := r.State == ReservationState_RESERVATION_STATE_REPLACED; !replaced {
			if r.ReplacedBy != "" {
				return invalid("reservation %s names a replacement but was not replaced", r.Id)
			}
			continue
		}
		n, ok := reservations[r.ReplacedBy]
		if !ok || n.Id == r.Id || replacements[n.Id] || n.CreatedHeight != r.ClosedHeight ||
			n.Vault != r.Vault || n.Denom != r.Denom || n.Handler != r.Handler || n.AllowPartial != r.AllowPartial {
			return invalid("reservation %s has no matching replacement", r.Id)
		}
		replacements[n.Id] = true
	}
	return nil
}

// validateLedgers checks that each ledger reserves exactly what the active
// reservations need.
func (g GenesisState) validateLedgers(vaults map[string]Vault) error {
	reserved := make(sums)
	for _, r := range g.Reservations {
		if r.IsActive() {
			if err := reserved.add(r.Vault, r.Denom, r.Remaining); err != nil {
				return err
			}
		}
	}
	seen := make(map[pair]bool, len(g.Ledgers))
	for _, l := range g.Ledgers {
		v, ok := vaults[l.Vault]
		if !ok || !slices.Contains(v.Denoms, l.Denom) || seen[pair{l.Vault, l.Denom}] {
			return invalid("ledger %.80q %.80q appears twice or has no vault that permits it", l.Vault, l.Denom)
		}
		seen[pair{l.Vault, l.Denom}] = true
		if l.Credited.IsNil() || l.Reserved.IsNil() || l.Reserved.IsNegative() || l.Credited.LT(l.Reserved) {
			return invalid("ledger %s %s has invalid amounts", l.Vault, l.Denom)
		}
		if want := reserved.get(l.Vault, l.Denom); !l.Reserved.Equal(want) {
			return invalid("ledger %s %s reserves %s but its reservations need %s", l.Vault, l.Denom, l.Reserved, want)
		}
		delete(reserved, pair{l.Vault, l.Denom})
	}
	if len(reserved) > 0 {
		return invalid("%d assets are reserved without a ledger", len(reserved))
	}
	return nil
}

func (g GenesisState) validateOperations() error {
	seen := make(map[pair]bool, len(g.Operations))
	for _, o := range g.Operations {
		if _, err := pledgeway.Address("signer", o.Signer); err != nil {
			return err
		}
		if err := pledgeway.ValidateID(o.OperationId, pledgeway.MaxOperationIDLength); err != nil {
			return err
		}
		key := pair{o.Signer, o.OperationId}
		if seen[key] || len(o.Digest) != 32 || o.Height < 0 {
			return invalid("operation %s of %s appears twice or is damaged", o.OperationId, o.Signer)
		}
		seen[key] = true
	}
	return nil
}
