package types

import (
	"cmp"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/pledgeway"
)

// DefaultGenesis is an empty book.
func DefaultGenesis() *GenesisState { return &GenesisState{Params: DefaultParams()} }

// tally adds amounts up by key.
type tally[K comparable] map[K]sdkmath.Int

func (t tally[K]) of(key K) sdkmath.Int {
	if v, ok := t[key]; ok {
		return v
	}
	return sdkmath.ZeroInt()
}

func (t tally[K]) add(key K, v sdkmath.Int) { t[key] = t.of(key).Add(v) }

type (
	pair     struct{ a, b string }
	numbered struct {
		a string
		n uint64
	}
)

// index lists records by key and refuses a repeated one.
func index[K comparable, V any](what string, list []V, key func(V) K) (map[K]V, error) {
	out := make(map[K]V, len(list))
	for _, v := range list {
		if _, ok := out[key(v)]; ok {
			return nil, invalid("%s %v appears twice", what, key(v))
		}
		out[key(v)] = v
	}
	return out, nil
}

// amounts refuses a missing, negative or oversized number.
func amounts(what string, list ...sdkmath.Int) error {
	for _, v := range list {
		if v.IsNil() || v.IsNegative() || v.BigInt().BitLen() > 200 {
			return invalid("%s has a missing, negative or oversized amount", what)
		}
	}
	return nil
}

func coins(what string, list sdk.Coins) error {
	if err := list.Validate(); err != nil {
		return invalid("%s: %v", what, err)
	}
	for _, c := range list {
		if err := amounts(what, c.Amount); err != nil {
			return err
		}
	}
	return nil
}

// Validate checks every record and that the ledgers agree with each other.
// The keeper compares them with the money.
func (g GenesisState) Validate() error {
	if err := g.Params.Validate(); err != nil {
		return err
	}
	venues, err := index("venue", g.Venues, func(v Venue) string { return v.Id })
	if err != nil {
		return err
	}
	for _, v := range g.Venues {
		if err := v.Validate(); err != nil {
			return err
		}
	}
	accounts, err := index("account", g.Accounts, func(a Account) string { return a.Id })
	if err != nil {
		return err
	}
	terms, err := index("terms", g.Terms, func(t AccountTerms) numbered { return numbered{t.Account, t.Terms.Version} })
	if err != nil {
		return err
	}
	if err := g.validateAccounts(accounts, terms); err != nil {
		return err
	}
	idle := make(tally[pair]) // what the balances must show
	pending := make(tally[pair])
	if err := g.validatePositions(venues, accounts, terms, idle); err != nil {
		return err
	}
	if err := g.validateHarvests(venues, accounts, terms, idle, pending); err != nil {
		return err
	}
	if err := g.validateBalances(accounts, idle, pending); err != nil {
		return err
	}
	return g.validateSimulated()
}

func (g GenesisState) validateAccounts(accounts map[string]Account, terms map[numbered]AccountTerms) error {
	versions := make(map[string]uint64)
	for _, t := range g.Terms {
		if _, ok := accounts[t.Account]; !ok || t.Terms.Version == 0 {
			return invalid("terms %d belong to no account", t.Terms.Version)
		}
		if err := t.Terms.Validate(); err != nil {
			return err
		}
		versions[t.Account]++
	}
	for _, a := range g.Accounts {
		if err := a.Validate(Ceilings().MaxFunders); err != nil {
			return err
		}
		if a.Custody != CustodyAddress(a.Id).String() {
			return invalid("account %s has another account's custody", a.Id)
		}
		if a.State != AccountState_ACCOUNT_STATE_OPEN && a.State != AccountState_ACCOUNT_STATE_WINDING_DOWN {
			return invalid("account %s has no known state", a.Id)
		}
		// Unique versions from 1 to the count leave no gap.
		if _, ok := terms[numbered{a.Id, a.TermsVersion}]; !ok || versions[a.Id] != a.TermsVersion || a.TermsVersion > MaxTermsVersions {
			return invalid("account %s does not have terms 1 to %d", a.Id, a.TermsVersion)
		}
	}
	return nil
}

func (g GenesisState) validatePositions(venues map[string]Venue, accounts map[string]Account, terms map[numbered]AccountTerms, idle tally[pair]) error {
	positions, err := index("position", g.Positions, func(p Position) pair { return pair{p.Account, p.Venue} })
	if err != nil {
		return err
	}
	type lotID struct {
		pair
		n uint64
	}
	if _, err := index("lot", g.Lots, func(l Lot) lotID { return lotID{pair{l.Account, l.Venue}, l.Lot} }); err != nil {
		return err
	}
	shares, open, provided := make(tally[pair]), make(map[pair]int), make(map[pair]sdk.Coins)
	for _, l := range g.Lots {
		key := pair{l.Account, l.Venue}
		p, ok := positions[key]
		if !ok || l.Lot == 0 || l.Lot >= p.NextLot {
			return invalid("lot %d belongs to no position", l.Lot)
		}
		what := "a lot of " + p.Scope
		if err := cmp.Or(amounts(what, l.InitialShares, l.Shares, l.Protected), coins(what, l.Provided)); err != nil {
			return err
		}
		if _, ok := terms[numbered{l.Account, l.TermsVersion}]; !ok {
			return invalid("%s has unknown terms", what)
		}
		if _, err := pledgeway.Address("principal", l.Principal); err != nil {
			return err
		}
		if l.Fees.IsNil() || l.FeeIndex.IsNil() || l.Shares.GT(l.InitialShares) || l.Shares.IsPositive() != l.Protected.IsPositive() {
			return invalid("%s does not agree with itself", what)
		}
		if l.Shares.IsPositive() {
			open[key]++
		}
		shares.add(key, l.Shares)
		provided[key] = provided[key].Add(l.Provided...)
	}
	for _, p := range g.Positions {
		key := pair{p.Account, p.Venue}
		if _, ok := accounts[p.Account]; !ok {
			return invalid("position %s belongs to no account", p.Scope)
		}
		v, ok := venues[p.Venue]
		if !ok || p.Scope != PositionScope(p.Account, p.Venue) || p.NextLot == 0 {
			return invalid("position %s has no venue", p.Scope)
		}
		if p.FeesOwed && v.FeeMode != FeeMode_FEE_MODE_CLAIMABLE {
			return invalid("position %s waits for fees that its venue does not pay out", p.Scope)
		}
		if err := cmp.Or(amounts(p.Scope, p.Shares), coins(p.Scope, p.Provided), coins(p.Scope, p.Withdrawn)); err != nil {
			return err
		}
		if !shares.of(key).Equal(p.Shares) || open[key] > int(Ceilings().MaxLots) || !provided[key].Equal(p.Provided) {
			return invalid("the lots of %s do not add up to it", p.Scope)
		}
		for _, c := range p.Provided {
			idle.add(pair{p.Account, c.Denom}, c.Amount.Neg())
		}
		for _, c := range p.Withdrawn {
			idle.add(pair{p.Account, c.Denom}, c.Amount)
		}
		if len(p.Withdrawn.Add(p.Provided...)) > 0 && !p.Withdrawn.Add(p.Provided...).DenomsSubsetOf(sdk.NewCoins(sdk.NewInt64Coin(v.Denoms[0], 1), sdk.NewInt64Coin(v.Denoms[1], 1))) {
			return invalid("position %s moved a coin its venue does not have", p.Scope)
		}
	}
	return nil
}

func (g GenesisState) validateHarvests(venues map[string]Venue, accounts map[string]Account, terms map[numbered]AccountTerms, idle, pending tally[pair]) error {
	if _, err := index("harvest", g.Harvests, func(h Harvest) numbered { return numbered{h.Account, h.Sequence} }); err != nil {
		return err
	}
	for _, h := range g.Harvests {
		a, ok := accounts[h.Account]
		if _, known := venues[h.Venue]; !ok || !known || h.Sequence == 0 || h.Sequence >= a.NextHarvest {
			return invalid("harvest %d belongs to no account", h.Sequence)
		}
		t, ok := terms[numbered{h.Account, h.TermsVersion}]
		if !ok || ValidateCoin(sdk.Coin{Denom: h.Denom, Amount: h.Amount}) != nil {
			return invalid("harvest %d of %s has no terms or amount", h.Sequence, h.Account)
		}
		treasury, retained, incentive := t.Terms.Split(h.Amount)
		key := pair{h.Account, h.Denom}
		for i, l := range []struct {
			leg  Leg
			want sdkmath.Int
		}{{h.Treasury, treasury}, {h.Retained, retained}, {h.Incentive, incentive}} {
			if l.leg.Amount.IsNil() || !l.leg.Amount.Equal(l.want) {
				return invalid("harvest %d of %s is not split as its terms say", h.Sequence, h.Account)
			}
			switch {
			case l.leg.State == LegState_LEG_STATE_PENDING && l.want.IsPositive():
				pending.add(key, l.want)
			case l.leg.State != LegState_LEG_STATE_SETTLED:
				return invalid("harvest %d of %s has a leg without a known state", h.Sequence, h.Account)
			case i == 1:
				idle.add(key, l.want)
			}
		}
	}
	for _, a := range g.Accounts {
		if a.NextHarvest == 0 {
			return invalid("account %s numbers its harvests from zero", a.Id)
		}
	}
	return nil
}

func (g GenesisState) validateBalances(accounts map[string]Account, idle, pending tally[pair]) error {
	balances, err := index("balance", g.Balances, func(b Balance) pair { return pair{b.Account, b.Denom} })
	if err != nil {
		return err
	}
	if _, err := index("funding", g.Fundings, func(f Funding) pair { return pair{f.Account, f.OperationId} }); err != nil {
		return err
	}
	funded := make(tally[pair])
	for _, f := range g.Fundings {
		if err := ValidateCoins(f.Amount); err != nil {
			return err
		}
		if _, err := pledgeway.Address("funder", f.Funder); err != nil {
			return err
		}
		for _, c := range f.Amount {
			funded.add(pair{f.Account, c.Denom}, c.Amount)
		}
	}
	for _, b := range g.Balances {
		key, what := pair{b.Account, b.Denom}, "the "+b.Denom+" of "+b.Account
		if _, ok := accounts[b.Account]; !ok || sdk.ValidateDenom(b.Denom) != nil {
			return invalid("a balance belongs to no account")
		}
		if err := amounts(what, b.Idle, b.Pending, b.Funded, b.Returned, b.Sold, b.Bought); err != nil {
			return err
		}
		want := idle.of(key).Add(b.Funded).Add(b.Bought).Sub(b.Returned).Sub(b.Sold)
		if !b.Idle.Equal(want) || !b.Pending.Equal(pending.of(key)) || !b.Funded.Equal(funded.of(key)) {
			return invalid("%s does not add up", what)
		}
	}
	for _, t := range []tally[pair]{idle, pending, funded} {
		for key, v := range t {
			if _, ok := balances[key]; !ok && !v.IsZero() {
				return invalid("the book moved %s that no balance shows", key.b)
			}
		}
	}
	return nil
}

func (g GenesisState) validateSimulated() error {
	pools, err := index("simulated pool", g.SimulatedPools, func(p SimulatedPool) string { return p.Id })
	if err != nil {
		return err
	}
	if _, err := index("simulated holder", g.SimulatedHolders, func(h SimulatedHolder) pair { return pair{h.Pool, h.Holder} }); err != nil {
		return err
	}
	shares := make(tally[string])
	for _, h := range g.SimulatedHolders {
		p, ok := pools[h.Pool]
		if !ok || p.FeeMode != FeeMode_FEE_MODE_CLAIMABLE {
			return invalid("a simulated holder belongs to no claimable pool")
		}
		if _, err := pledgeway.Address("holder", h.Holder); err != nil {
			return err
		}
		if err := amounts("a holder of "+p.Id, h.Shares, h.ClaimIndexA, h.ClaimIndexB, h.CreditA, h.CreditB); err != nil {
			return err
		}
		if h.ClaimIndexA.GT(p.ClaimIndexA) || h.ClaimIndexB.GT(p.ClaimIndexB) {
			return invalid("a holder of %s is ahead of it", p.Id)
		}
		shares.add(h.Pool, h.Shares)
	}
	for _, p := range g.SimulatedPools {
		if err := p.Validate(); err != nil {
			return err
		}
		if p.FeeMode == FeeMode_FEE_MODE_CLAIMABLE && !shares.of(p.Id).Equal(p.Shares) {
			return invalid("the holders of %s do not have its shares", p.Id)
		}
	}
	return nil
}
