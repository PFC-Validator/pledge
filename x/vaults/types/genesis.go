package types

import (
	"slices"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/pledgeway"
)

// maxTotal bounds the amounts that are sums or products, so that arithmetic
// on imported state cannot overflow.
var maxTotal = power(192)

// DefaultGenesis is an empty module.
func DefaultGenesis() *GenesisState { return &GenesisState{Params: DefaultParams()} }

// poolSums is what a pool's records add up to.
type poolSums struct {
	pool                                          Pool
	shares, pending, payable, principal, interest sdkmath.Int
	locked                                        map[string]sdkmath.Int
	requests                                      uint64
}

func add(total *sdkmath.Int, amount sdkmath.Int) { *total = total.Add(amount) }

// Validate checks every record and that the records agree with each other.
func (g GenesisState) Validate() error {
	if err := g.Params.Validate(); err != nil {
		return err
	}
	zero := sdkmath.ZeroInt()
	pools := make(map[string]*poolSums, len(g.Pools))
	for _, p := range g.Pools {
		if err := p.validate(); err != nil {
			return err
		}
		if pools[p.Id] != nil {
			return invalid("pool %s appears twice", p.Id)
		}
		pools[p.Id] = &poolSums{pool: p, shares: zero, pending: zero, payable: zero, principal: zero, interest: zero, locked: map[string]sdkmath.Int{}}
	}
	for _, r := range g.Requests {
		s := pools[r.Pool]
		if s == nil || r.Id == 0 || r.Id > s.pool.LastRequest {
			return invalid("request %d has no pool %.260q", r.Id, r.Pool)
		}
		if err := s.addRequest(r); err != nil {
			return err
		}
	}
	type key struct{ object, account string }
	seen := map[key]bool{}
	for _, h := range g.Shares {
		s := pools[h.Pool]
		if s == nil || seen[key{h.Pool, h.Owner}] {
			return invalid("the shares of %.80q in pool %.260q are repeated or have no pool", h.Owner, h.Pool)
		}
		seen[key{h.Pool, h.Owner}] = true
		if _, err := pledgeway.Address("owner", h.Owner); err != nil {
			return err
		}
		if ValidateShares(h.Amount) != nil || !inRange(h.Locked, h.Amount) || !h.Locked.Equal(s.lockedBy(h.Owner)) {
			return invalid("the shares of %s in pool %s do not match the exits", h.Owner, h.Pool)
		}
		delete(s.locked, h.Owner)
		add(&s.shares, h.Amount)
	}
	clear(seen)
	for _, l := range g.Lines {
		s := pools[l.Pool]
		if s == nil || seen[key{l.Pool, l.Borrower}] {
			return invalid("the line of %.80q in pool %.260q is repeated or has no pool", l.Borrower, l.Pool)
		}
		seen[key{l.Pool, l.Borrower}] = true
		if err := l.validate(s.pool); err != nil {
			return err
		}
		l.Accrue(s.pool)
		add(&s.principal, l.Principal)
		add(&s.interest, l.Interest)
	}
	for _, p := range g.Pools {
		s := pools[p.Id]
		if len(s.locked) > 0 || s.requests != p.LastRequest || !s.shares.Equal(p.TotalShares) || !s.pending.Equal(p.PendingDeposits) ||
			!s.payable.Equal(p.Payable) || !s.principal.Equal(p.Principal) || !s.interest.Equal(p.Interest) {
			return invalid("the records of pool %s do not add up to it", p.Id)
		}
	}
	return g.validateIssuers()
}

func (s *poolSums) lockedBy(owner string) sdkmath.Int {
	if v, ok := s.locked[owner]; ok {
		return v
	}
	return sdkmath.ZeroInt()
}

func (s *poolSums) addRequest(r Request) error {
	if _, err := pledgeway.Address("owner", r.Owner); err != nil {
		return err
	}
	if err := pledgeway.ValidateID(r.OperationId, pledgeway.MaxOperationIDLength); err != nil {
		return err
	}
	for _, i := range []sdkmath.Int{r.Amount, r.Remaining, r.MinOut, r.Out, r.Payable, r.Paid} {
		if !inRange(i, maxTotal) {
			return invalid("request %d of pool %s has an amount out of range", r.Id, r.Pool)
		}
	}
	if !r.Amount.IsPositive() || r.Remaining.GT(r.Amount) || r.IsPending() != r.Remaining.IsPositive() ||
		r.State < RequestState_REQUEST_STATE_PENDING || r.State > RequestState_REQUEST_STATE_CANCELLED ||
		r.RequestedUnixTime < 0 || r.DueUnixTime < r.RequestedUnixTime || r.IsPending() != (r.ClosedHeight == 0) {
		return invalid("request %d of pool %s is not in a possible state", r.Id, r.Pool)
	}
	var owed sdkmath.Int
	switch r.Kind {
	case RequestKind_REQUEST_KIND_DEPOSIT:
		add(&s.pending, r.Remaining)
		owed = sdkmath.ZeroInt()
		if r.State == RequestState_REQUEST_STATE_RETURNED || r.State == RequestState_REQUEST_STATE_CANCELLED {
			owed = r.Amount
		}
	case RequestKind_REQUEST_KIND_EXIT:
		if r.IsPending() {
			s.locked[r.Owner] = s.lockedBy(r.Owner).Add(r.Remaining)
		}
		owed = r.Out
	default:
		return invalid("request %d of pool %s has no kind", r.Id, r.Pool)
	}
	if !r.Payable.Add(r.Paid).Equal(owed) {
		return invalid("request %d of pool %s was paid %s and is owed %s of %s", r.Id, r.Pool, r.Paid, r.Payable, owed)
	}
	add(&s.payable, r.Payable)
	s.requests++
	return nil
}

func (p Pool) validate() error {
	if _, _, err := pledgeway.ParseRef(p.Id, Ceilings().MaxIdLength); err != nil {
		return err
	}
	if _, err := pledgeway.Address("manager", p.Manager); err != nil {
		return err
	}
	if err := p.Terms.Validate(Ceilings()); err != nil {
		return err
	}
	if p.Custody != CustodyVault(p.Id) {
		return invalid("pool %s has another pool's custody", p.Id)
	}
	for _, i := range []sdkmath.Int{
		p.TotalShares, p.Cash, p.Principal, p.Interest, p.DebtIndex, p.PendingDeposits, p.Payable, p.Reserve,
		p.SubsidyRemainder, p.Recovering, p.SubsidyPaid, p.WrittenOff, p.Recovered, p.Traded,
	} {
		if !inRange(i, maxTotal) {
			return invalid("pool %s has an amount out of range", p.Id)
		}
	}
	if p.TotalShares.GT(MaxShares) || p.SubsidyRemainder.GTE(interestScale) || p.Recovered.GT(p.WrittenOff) || p.DebtIndex.GT(power(64)) ||
		p.AccruedUnixTime < 0 || p.RecoveredUnixTime < 0 || p.TradeDay < 0 || p.CreatedHeight < 0 {
		return invalid("pool %s is not in a possible state", p.Id)
	}
	if !slices.EqualFunc(p.Holdings, p.Terms.Holdings, func(h Holding, t HoldingTerms) bool {
		return h.Denom == t.Denom && inRange(h.Amount, maxTotal)
	}) {
		return invalid("the holdings of pool %s do not match its terms", p.Id)
	}
	return nil
}

func (l Line) validate(p Pool) error {
	if _, err := pledgeway.Address("borrower", l.Borrower); err != nil {
		return err
	}
	for _, i := range []sdkmath.Int{l.Ceiling, l.Principal, l.Interest, l.DebtIndex, l.WrittenOff} {
		if !inRange(i, maxTotal) {
			return invalid("the line of %s in pool %s has an amount out of range", l.Borrower, l.Pool)
		}
	}
	if !p.Terms.Lends() || l.Principal.GT(MaxAmount) || l.DebtIndex.GT(p.DebtIndex) || l.ActiveUnixTime < 0 || l.RepayByUnixTime < 0 ||
		l.WrittenOff.IsPositive() && l.Principal.IsPositive() || l.Interest.IsPositive() && l.Principal.IsZero() {
		return invalid("the line of %s in pool %s is not in a possible state", l.Borrower, l.Pool)
	}
	return nil
}

func (g GenesisState) validateIssuers() error {
	owed := make(map[string]sdkmath.Int, len(g.Issuers))
	for _, i := range g.Issuers {
		if _, _, err := pledgeway.ParseRef(i.Id, Ceilings().MaxIdLength); err != nil {
			return err
		}
		if _, err := pledgeway.Address("owner", i.Owner); err != nil {
			return err
		}
		if _, ok := owed[i.Id]; ok {
			return invalid("issuer %s appears twice", i.Id)
		}
		if i.Denom != IssuedDenom(i.Id) || sdk.ValidateDenom(i.Denom) != nil || ValidateAmount(i.Ceiling) != nil || !inRange(i.Outstanding, i.Ceiling) {
			return invalid("issuer %s is not in a possible state", i.Id)
		}
		owed[i.Id] = i.Outstanding
	}
	type key struct{ issuer, account string }
	seen := make(map[key]bool, len(g.Minters))
	for _, m := range g.Minters {
		left, ok := owed[m.Issuer]
		if !ok || seen[key{m.Issuer, m.Minter}] {
			return invalid("minter %.80q of issuer %.260q is repeated or has no issuer", m.Minter, m.Issuer)
		}
		seen[key{m.Issuer, m.Minter}] = true
		if _, err := pledgeway.Address("minter", m.Minter); err != nil {
			return err
		}
		if !inRange(m.Ceiling, MaxAmount) || !inRange(m.Outstanding, left) {
			return invalid("minter %s of issuer %s is not in a possible state", m.Minter, m.Issuer)
		}
		owed[m.Issuer] = left.Sub(m.Outstanding)
	}
	for _, i := range g.Issuers {
		if !owed[i.Id].IsZero() {
			return invalid("the minters of issuer %s do not owe what is outstanding", i.Id)
		}
	}
	return nil
}
