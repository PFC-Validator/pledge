package types

import (
	"bytes"
	"slices"
	"strings"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	transfertypes "github.com/cosmos/ibc-go/v11/modules/apps/transfer/types"

	"github.com/terra-money/core/v2/x/pledgeway"
)

// DefaultGenesis is an empty module.
func DefaultGenesis() *GenesisState { return &GenesisState{Params: DefaultParams()} }

type versionKey struct {
	route   string
	version uint64
}

type packetKey struct {
	channel  string
	sequence uint64
}

// checker holds what the later tables are compared with. Whatever follows
// from a request is worked out again from its terms and its legs, so that no
// imported record can claim more than they prove.
type checker struct {
	GenesisState
	accounts  map[string]Account
	routes    map[string]Route
	versions  map[versionKey]RouteConfig
	requests  map[string]bool
	legs      map[string][]Leg
	receipts  map[string]Receipt
	mints     map[string]Mint
	packets   map[packetKey]bool
	evidence  map[string]string
	movements map[Movement]bool // what the requests prove, without a place in the ledger
	held      map[LedgerKey]sdkmath.Int
	inFlight  map[LedgerKey]sdkmath.Int
	explained map[uint64]sdkmath.Int
	open      map[LedgerKey]uint64
}

// Validate checks every record and that the records agree with each other.
func (g GenesisState) Validate() error {
	if err := g.Params.Validate(); err != nil {
		return err
	}
	c := checker{
		GenesisState: g, accounts: map[string]Account{}, routes: map[string]Route{}, versions: map[versionKey]RouteConfig{},
		requests: map[string]bool{}, legs: map[string][]Leg{}, receipts: map[string]Receipt{}, mints: map[string]Mint{},
		packets: map[packetKey]bool{}, evidence: map[string]string{}, movements: map[Movement]bool{},
		held: map[LedgerKey]sdkmath.Int{}, inFlight: map[LedgerKey]sdkmath.Int{}, explained: map[uint64]sdkmath.Int{}, open: map[LedgerKey]uint64{},
	}
	for _, check := range []func() error{c.checkAccounts, c.checkRoutes, c.checkMints, c.checkRequests, c.checkBooked, c.checkEvidence, c.checkIncidents, c.checkLedgers, c.checkOperations} {
		if err := check(); err != nil {
			return err
		}
	}
	return nil
}

// CheckCommitments checks what the applicants signed. An export does not know
// the ID of its chain, so this is not a part of Validate.
func (g GenesisState) CheckCommitments(chainID string) error {
	for _, r := range g.Requests {
		if commitment, err := r.Terms.Commitment(chainID); err != nil || !bytes.Equal(commitment, r.Commitment) {
			return invalid("the commitment of request %s is not for these terms on chain %s", r.Terms.Request, chainID)
		}
	}
	return nil
}

func (c *checker) checkAccounts() error {
	for _, a := range c.Accounts {
		if err := a.Validate(Ceilings()); err != nil {
			return err
		}
		if _, ok := c.accounts[a.Id]; ok || a.CreatedHeight < 0 {
			return invalid("account %s appears twice or has a negative height", a.Id)
		}
		c.accounts[a.Id] = a
	}
	return nil
}

func (c *checker) checkRoutes() error {
	for _, r := range c.Routes {
		if _, _, err := pledgeway.ParseRef(r.Id, Ceilings().MaxIdLength); err != nil {
			return err
		}
		if _, err := pledgeway.Address("owner", r.Owner); err != nil {
			return err
		}
		if _, ok := c.routes[r.Id]; ok || r.CreatedHeight < 0 {
			return invalid("route %s appears twice or has a negative height", r.Id)
		}
		if r.LatestVersion == 0 || r.ActiveVersion > r.LatestVersion {
			return invalid("route %s has no version %d", r.Id, max(r.ActiveVersion, 1))
		}
		c.routes[r.Id] = r
	}
	last := map[string]uint64{}
	for _, v := range c.Versions {
		r, ok := c.routes[v.Route]
		if !ok || v.Version != last[v.Route]+1 || v.Height < 0 {
			return invalid("version %d of route %.80q is out of order or has no route", v.Version, v.Route)
		}
		last[v.Route] = v.Version
		if err := v.Config.Validate(Ceilings()); err != nil {
			return err
		}
		a, ok := c.accounts[v.Config.Account]
		if !ok || a.Owner != r.Owner || !slices.Contains(a.Denoms, v.Config.Denom) {
			return invalid("route %s cannot draw %s from account %s", r.Id, v.Config.Denom, v.Config.Account)
		}
		c.versions[versionKey{v.Route, v.Version}] = v.Config
	}
	for _, r := range c.Routes {
		if last[r.Id] != r.LatestVersion {
			return invalid("route %s has %d versions, not %d", r.Id, last[r.Id], r.LatestVersion)
		}
	}
	return nil
}

func (c *checker) checkMints() error {
	for _, m := range c.SimulatedMints {
		if len(m.Nonce) != WordLength || m.Id != MintID(m.SourceDomain, m.Nonce) || len(m.MessageHash) != 32 {
			return invalid("mint %.120q has a damaged nonce or message", m.Id)
		}
		if m.Adapter != SimulatedAdapter || !m.Simulated {
			return invalid("mint %s is not marked as simulated", m.Id)
		}
		if _, err := pledgeway.Address("recipient", m.Recipient); err != nil {
			return err
		}
		if err := sdk.ValidateDenom(m.Denom); err != nil {
			return invalid("%v", err)
		}
		if err := ValidateAmount(m.Amount); err != nil {
			return err
		}
		if _, ok := c.mints[m.Id]; ok || m.Height < 0 {
			return invalid("mint %s appears twice or has a negative height", m.Id)
		}
		c.mints[m.Id] = m
	}
	return nil
}

func (c *checker) checkRequests() error {
	for _, l := range c.Legs {
		if uint32(len(c.legs[l.Request])) != l.Index || l.Index > 1 || l.UpdatedHeight < 0 {
			return invalid("leg %d of request %.80q is out of order", l.Index, l.Request)
		}
		c.legs[l.Request] = append(c.legs[l.Request], l)
	}
	for _, r := range c.Receipts {
		if _, ok := c.receipts[r.Request]; ok {
			return invalid("request %.80q has two receipts", r.Request)
		}
		c.receipts[r.Request] = r
	}
	receipts, legs := 0, 0
	for _, r := range c.Requests {
		if err := c.checkRequest(r); err != nil {
			return err
		}
		if _, ok := c.receipts[r.Terms.Request]; ok {
			receipts++
		}
		legs += len(c.legs[r.Terms.Request])
	}
	if receipts != len(c.Receipts) || legs != len(c.Legs) {
		return invalid("a leg or a receipt has no request")
	}
	return nil
}

func (c *checker) checkRequest(r Request) error {
	t := r.Terms
	if err := t.Validate(Ceilings()); err != nil {
		return err
	}
	bad := func(what string) error { return invalid("request %s: %s", t.Request, what) }
	if c.requests[t.Request] || r.OpenedHeight < 0 {
		return bad("appears twice or has a negative height")
	}
	c.requests[t.Request] = true
	config, ok := c.versions[versionKey{t.Route, t.RouteVersion}]
	if !ok || r.Account != config.Account || r.Denom != config.Denom {
		return bad("does not match its route")
	}
	if want := c.accounts[r.Account].Recovery; r.Recovery != want && (want != "" || r.Recovery != t.Applicant) {
		return bad("has another recovery destination")
	}
	if _, err := config.Ibc.Remote(t.Beneficiary); err != nil {
		return err
	}
	if t.AmountOut.GT(config.MaxAmount) || config.Cctp == nil && !t.AmountIn.Equal(t.AmountOut) {
		return bad("sends an amount that the route does not allow")
	}
	if r.Held.IsNil() || r.Recovered.IsNil() || r.Recovered.IsNegative() || r.Recovered.IsPositive() && !r.Ended() {
		return bad("has invalid amounts")
	}
	for i, s := range r.RiskScopes {
		if s != "route/"+t.Route && s != "intermediate_account/"+r.Account || slices.Contains(r.RiskScopes[:i], s) {
			return bad("holds capacity in a scope that is not its own")
		}
	}

	legs := c.legs[t.Request]
	held, holder := sdkmath.ZeroInt(), Holder_HOLDER_INTERMEDIATE
	if config.Cctp == nil {
		if len(legs) != 1 {
			return bad("needs one leg")
		}
		held = t.AmountIn
		c.prove(r, MovementKind_MOVEMENT_KIND_DEPOSIT, held, BankEvidence(t.Request))
	} else {
		if len(legs) != 2 {
			return bad("needs two legs")
		}
		var err error
		if held, holder, err = c.checkCCTP(r, *config.Cctp, legs[0]); err != nil {
			return err
		}
	}
	return c.checkIBC(r, config, legs, held, holder)
}

// prove notes evidence that a request must have used and the movement that
// must have followed from it.
func (c *checker) prove(r Request, kind MovementKind, amount sdkmath.Int, evidence string) {
	c.movements[Movement{Account: r.Account, Denom: r.Denom, Kind: kind, Request: r.Terms.Request, Evidence: evidence + " " + amount.String()}] = true
}

func (c *checker) use(id, request string) error {
	if by, ok := c.evidence[id]; ok {
		return invalid("requests %s and %s share evidence %s", by, request, id)
	}
	c.evidence[id] = request
	return nil
}

// checkCCTP returns what the leg has put into the account, and who has the
// money.
func (c *checker) checkCCTP(r Request, config CCTPConfig, l Leg) (sdkmath.Int, Holder, error) {
	fail := func(what string) (sdkmath.Int, Holder, error) {
		return sdkmath.Int{}, 0, invalid("CCTP leg of request %s: %s", l.Request, what)
	}
	if l.Kind != LegKind_LEG_KIND_CCTP || l.Adapter != config.Adapter || l.Simulated != (l.Adapter == SimulatedAdapter) || l.Packet != nil ||
		l.Amount.IsNil() || !l.Amount.Equal(r.Terms.AmountIn) {
		return fail("does not match its request")
	}
	steps := slices.Index([]LegState{
		LegState_LEG_STATE_WAITING, LegState_LEG_STATE_BURNED, LegState_LEG_STATE_ATTESTED, LegState_LEG_STATE_CONFIRMED,
	}, l.State)
	if steps < 0 || (l.Burn != nil) != (steps >= 1) || (l.Attestation != nil) != (steps >= 2) || (l.Mint != "") != (steps >= 3) {
		return fail("the evidence does not match the state")
	}
	held, holder, last := sdkmath.ZeroInt(), Holder_HOLDER_SOURCE, ""
	if b := l.Burn; b != nil {
		if err := b.Validate(); err != nil {
			return sdkmath.Int{}, 0, err
		}
		holder, last = Holder_HOLDER_CCTP, BurnEvidence(config.SourceDomain, *b)
		if err := c.use(last, l.Request); err != nil {
			return sdkmath.Int{}, 0, err
		}
	}
	if a := l.Attestation; a != nil {
		if len(a.MessageHash) != 32 || len(a.Nonce) != WordLength || a.Fee.IsNil() || a.Fee.IsNegative() || a.Fee.GT(r.Terms.MaxFee) || a.Finality < config.MinFinality {
			return fail("the attestation is damaged")
		}
		last = MessageEvidence(config.SourceDomain, a.Nonce)
		if err := c.use(last, l.Request); err != nil {
			return sdkmath.Int{}, 0, err
		}
	}
	if l.Mint != "" {
		held, holder, last = r.Terms.AmountIn.Sub(l.Attestation.Fee), Holder_HOLDER_INTERMEDIATE, MintEvidence(l.Mint)
		if l.Mint != MintID(config.SourceDomain, l.Attestation.Nonce) {
			return fail("the mint is not the message's")
		}
		if l.Simulated {
			m, ok := c.mints[l.Mint]
			if !ok || m.Recipient != AccountAddress(r.Account).String() || m.Denom != r.Denom || !m.Amount.Equal(held) || !bytes.Equal(m.MessageHash, l.Attestation.MessageHash) {
				return fail("the simulated mint does not match")
			}
		}
		if err := c.use(last, l.Request); err != nil {
			return sdkmath.Int{}, 0, err
		}
		c.prove(r, MovementKind_MOVEMENT_KIND_MINT, held, last)
	}
	if l.Holder != holder || l.LastEvidence != last {
		return fail("the holder or the latest evidence does not match the state")
	}
	return held, holder, nil
}

func (c *checker) checkIBC(r Request, config RouteConfig, legs []Leg, held sdkmath.Int, holder Holder) error {
	t, l := r.Terms, legs[len(legs)-1]
	bad := func(what string) error { return invalid("IBC leg of request %s: %s", l.Request, what) }
	if l.Kind != LegKind_LEG_KIND_IBC || l.Adapter != "" || l.Simulated || l.Burn != nil || l.Attestation != nil || l.Mint != "" ||
		l.Amount.IsNil() || !l.Amount.Equal(t.AmountOut) {
		return bad("does not match its request")
	}
	funded := holder == Holder_HOLDER_INTERMEDIATE
	key := LedgerKey{Account: r.Account, Denom: r.Denom}
	last, evidence := "", ""
	if p := l.Packet; p != nil {
		if p.Port != transfertypes.PortID || p.Channel != config.Ibc.Channel || p.CounterpartyPort != transfertypes.PortID ||
			p.CounterpartyChannel != config.Ibc.CounterpartyChannel || p.Sequence == 0 || p.TimeoutNanos == 0 || !bytes.Equal(p.DataHash, config.PacketHash(t)) ||
			p.DestinationTrace != config.DestinationTrace || p.DestinationDenom != config.DestinationDenom() ||
			p.Effect.Module != ModuleName || p.Effect.Kind != EffectSend || p.Effect.Id != t.Request {
			return bad("the packet is not the one that the terms allow")
		}
		if !funded || c.packets[packetKey{p.Channel, p.Sequence}] {
			return bad("the packet was sent without a mint or belongs to two requests")
		}
		c.packets[packetKey{p.Channel, p.Sequence}] = true
		last = PacketEvidence(p.Channel, p.Sequence, OutcomeSent)
		held = held.Sub(t.AmountOut)
		c.prove(r, MovementKind_MOVEMENT_KIND_SEND, t.AmountOut, SendEvidence(p.Channel, t.Request))
		failed := l.State == LegState_LEG_STATE_REFUNDED || l.State == LegState_LEG_STATE_STRANDED
		switch {
		case l.State == LegState_LEG_STATE_CONFIRMED:
			evidence = PacketEvidence(p.Channel, p.Sequence, OutcomeSuccess)
		case failed && l.LastEvidence == PacketEvidence(p.Channel, p.Sequence, OutcomeError), failed && l.LastEvidence == PacketEvidence(p.Channel, p.Sequence, OutcomeTimeout):
			evidence = l.LastEvidence
		}
		if evidence != "" {
			last = evidence
			if err := c.use(evidence, t.Request); err != nil {
				return err
			}
		}
	}

	valid := false
	switch l.State {
	case LegState_LEG_STATE_WAITING:
		want := RequestState_REQUEST_STATE_AWAITING_MINT
		if funded {
			want = RequestState_REQUEST_STATE_READY
		}
		valid = l.Packet == nil && r.State == want
	case LegState_LEG_STATE_CANCELLED:
		valid, holder, last = l.Packet == nil && funded && r.State == RequestState_REQUEST_STATE_RECOVERED, Holder_HOLDER_RECOVERY, UnsentEvidence(t.Request)
	case LegState_LEG_STATE_SUBMITTED:
		valid, holder = l.Packet != nil && r.State == RequestState_REQUEST_STATE_IN_FLIGHT, Holder_HOLDER_IBC
		add(c.inFlight, key, t.AmountOut)
	case LegState_LEG_STATE_CONFIRMED:
		valid, holder = evidence != "" && r.State == RequestState_REQUEST_STATE_DELIVERED, Holder_HOLDER_BENEFICIARY
	case LegState_LEG_STATE_STRANDED:
		valid, holder = evidence != "" && r.State == RequestState_REQUEST_STATE_STRANDED, Holder_HOLDER_UNPROVEN
	case LegState_LEG_STATE_REFUNDED:
		valid = evidence != "" && (r.State == RequestState_REQUEST_STATE_REFUNDED || r.State == RequestState_REQUEST_STATE_RECOVERED)
		if r.State == RequestState_REQUEST_STATE_RECOVERED {
			holder = Holder_HOLDER_RECOVERY
		}
		held = held.Add(t.AmountOut)
		c.prove(r, MovementKind_MOVEMENT_KIND_REFUND, t.AmountOut, evidence)
	}
	if !valid || l.Holder != holder || l.LastEvidence != last {
		return bad("the state, the holder and the evidence do not match")
	}

	// Recovery takes everything that is held.
	if r.Recovered.IsPositive() {
		if !r.Recovered.Equal(held) {
			return bad("the recovered amount was not held")
		}
		c.prove(r, MovementKind_MOVEMENT_KIND_RECOVERY, held, BankEvidence(t.Request))
		held = sdkmath.ZeroInt()
	}
	if !r.Held.Equal(held) || r.State == RequestState_REQUEST_STATE_RECOVERED && !r.Recovered.IsPositive() {
		return bad("the request holds another amount")
	}
	add(c.held, key, held)
	return c.checkReceipt(r, config, legs)
}

func (c *checker) checkReceipt(r Request, config RouteConfig, legs []Leg) error {
	t := r.Terms
	got, ok := c.receipts[t.Request]
	if ok != r.Ended() {
		return invalid("request %s is %s and must have a receipt only if it has ended", t.Request, r.State)
	}
	if !ok {
		return nil
	}
	want := Receipt{
		Request: t.Request, Route: t.Route, RouteVersion: t.RouteVersion, Outcome: Outcome_OUTCOME_DELIVERED, Recipient: t.Beneficiary,
		Denom: config.DestinationDenom(), Amount: t.AmountOut, Simulated: legs[0].Simulated, Evidence: legs[len(legs)-1].LastEvidence, Effect: got.Effect,
	}
	kind := EffectDelivery
	if r.State == RequestState_REQUEST_STATE_RECOVERED {
		kind = EffectRecovery
		want.Outcome, want.Recipient, want.Denom, want.Amount = Outcome_OUTCOME_RECOVERED, r.Recovery, r.Denom, r.Recovered
	}
	if got.Amount.IsNil() || !got.Amount.Equal(want.Amount) || got.Effect.Module != ModuleName || got.Effect.Kind != kind || got.Effect.Id != t.Request {
		return invalid("the receipt of request %s has another amount or effect", t.Request)
	}
	want.Amount = got.Amount
	if got != want {
		return invalid("the receipt of request %s does not match its outcome", t.Request)
	}
	return nil
}

// checkBooked matches the mints that owners booked. One that a request has
// attested belongs to the request.
func (c *checker) checkBooked() error {
	for _, v := range c.Movements {
		if v.Kind != MovementKind_MOVEMENT_KIND_UNCLAIMED_MINT {
			continue
		}
		m, ok := c.mints[strings.TrimPrefix(v.Evidence, MintEvidence(""))]
		if !ok || v.Evidence != MintEvidence(m.Id) || v.Request != "" || v.Incident != 0 || m.Recipient != AccountAddress(v.Account).String() || m.Denom != v.Denom || v.Amount.IsNil() || !m.Amount.Equal(v.Amount) {
			return invalid("movement %d of %s in account %.80q books no mint", v.Sequence, v.Denom, v.Account)
		}
		if by, ok := c.evidence[MessageEvidence(m.SourceDomain, m.Nonce)]; ok {
			return invalid("mint %s was booked and belongs to request %s", m.Id, by)
		}
		if err := c.use(v.Evidence, BookedBy(v.Account)); err != nil {
			return err
		}
	}
	return nil
}

func (c *checker) checkEvidence() error {
	for _, e := range c.Evidence {
		if by, ok := c.evidence[e.Id]; !ok || by != e.Request {
			return invalid("evidence %.200q is listed twice or proves nothing about request %.80q", e.Id, e.Request)
		}
		delete(c.evidence, e.Id)
	}
	if len(c.evidence) > 0 {
		return invalid("%d pieces of evidence that requests used are missing", len(c.evidence))
	}
	return nil
}

func (c *checker) checkIncidents() error {
	for n, i := range c.Incidents {
		bad := func(what string) error { return invalid("incident %d: %s", i.Id, what) }
		key := LedgerKey{Account: i.Account, Denom: i.Denom}
		if i.Id != uint64(n)+1 || !slices.Contains(c.accounts[i.Account].Denoms, i.Denom) {
			return bad("is out of order or has no account")
		}
		if err := ValidateAmount(i.Shortfall); err != nil {
			return err
		}
		if i.Explained.IsNil() || i.Explained.IsNegative() || i.Explained.GT(i.Shortfall) {
			return bad("explains more than was missing")
		}
		if err := ValidateText("note", i.Note, !i.Open()); err != nil {
			return err
		}
		if err := c.checkSample(i.Opened, key); err != nil {
			return err
		}
		if m := i.Opened.Missing(); !m.IsPositive() || m.GT(i.Shortfall) {
			return bad("the first sample does not show the shortfall")
		}
		c.explained[i.Id] = i.Explained
		switch i.State {
		case IncidentState_INCIDENT_STATE_OPEN:
			if c.open[key] != 0 || i.Resolved != nil || i.ResolvedHeight != 0 || i.Note != "" {
				return bad("is open together with another, or has a resolution")
			}
			c.open[key] = i.Id
		case IncidentState_INCIDENT_STATE_RESOLVED:
			if i.Resolved == nil {
				return bad("has no sample that ended it")
			}
			if err := c.checkSample(*i.Resolved, key); err != nil {
				return err
			}
			if !i.Explained.Equal(i.Shortfall) || i.Resolved.Missing().IsPositive() || i.Resolved.Height <= i.Opened.Height || i.ResolvedHeight < i.Resolved.Height {
				return bad("was resolved without an explanation or a fresh sample")
			}
		default:
			return bad("has no state")
		}
	}
	return nil
}

func (c *checker) checkSample(s Sample, key LedgerKey) error {
	if s.Account != key.Account || s.Denom != key.Denom || s.Height < 0 || s.Balance.IsNil() || s.Expected.IsNil() || s.Unconfirmed.IsNil() ||
		s.Balance.IsNegative() || s.Expected.IsNegative() || s.Unconfirmed.IsNegative() || s.Unconfirmed.GT(s.Expected) {
		return invalid("a sample of %s in account %s is damaged", key.Denom, key.Account)
	}
	return nil
}

func (c *checker) checkLedgers() error {
	movements, samples := map[LedgerKey][]Movement{}, map[LedgerKey][]Sample{}
	for _, m := range c.Movements {
		key := LedgerKey{Account: m.Account, Denom: m.Denom}
		if m.Sequence != uint64(len(movements[key]))+1 || m.Height < 0 {
			return invalid("movement %d of %s in account %.80q is out of order", m.Sequence, m.Denom, m.Account)
		}
		movements[key] = append(movements[key], m)
	}
	for _, s := range c.Samples {
		key := LedgerKey{Account: s.Account, Denom: s.Denom}
		if n := len(samples[key]); n > 0 && samples[key][n-1].Height >= s.Height {
			return invalid("the samples of %s in account %.80q are out of order", s.Denom, s.Account)
		}
		samples[key] = append(samples[key], s)
	}
	for _, i := range c.Incidents {
		key := LedgerKey{Account: i.Account, Denom: i.Denom}
		samples[key] = append(samples[key], i.Opened)
		if i.Resolved != nil {
			samples[key] = append(samples[key], *i.Resolved)
		}
	}
	seen := map[LedgerKey]bool{}
	for _, l := range c.Ledgers {
		key := LedgerKey{Account: l.Account, Denom: l.Denom}
		if seen[key] || !slices.Contains(c.accounts[l.Account].Denoms, l.Denom) {
			return invalid("ledger %.80q %.80q appears twice or has no account", l.Account, l.Denom)
		}
		seen[key] = true
		if err := c.checkLedger(l, movements[key], samples[key]); err != nil {
			return err
		}
		delete(movements, key)
		delete(samples, key)
	}
	want := 0
	for _, a := range c.Accounts {
		want += len(a.Denoms)
	}
	if len(seen) != want || len(movements) > 0 || len(samples) > 0 {
		return invalid("an account has no ledger, or a movement or a sample has none")
	}
	if len(c.movements) > 0 {
		return invalid("%d movements that requests prove are missing", len(c.movements))
	}
	for _, i := range c.Incidents {
		if !c.explained[i.Id].IsZero() {
			return invalid("incident %d counts corrections that are not in the ledger", i.Id)
		}
	}
	if k := c.Checked; k != nil && !seen[*k] {
		return invalid("the last checked ledger does not exist")
	}
	return nil
}

// checkLedger replays the movements.
func (c *checker) checkLedger(l Ledger, movements []Movement, samples []Sample) error {
	bad := func(what string) error { return invalid("ledger %s %s: %s", l.Account, l.Denom, what) }
	key := LedgerKey{Account: l.Account, Denom: l.Denom}
	for _, a := range []sdkmath.Int{l.Opening, l.Credited, l.Debited, l.Held, l.InFlight} {
		if a.IsNil() || a.IsNegative() || a.BigInt().BitLen() > 224 {
			return bad("has an amount out of range")
		}
	}
	if l.Movements != uint64(len(movements)) || l.Incident != c.open[key] {
		return bad("has other movements or another incident")
	}
	at := NewLedger(l.Account, l.Denom, l.Opening)
	expected := []sdkmath.Int{at.Expected()}
	for _, m := range movements {
		if err := ValidateAmount(m.Amount); err != nil {
			return err
		}
		if m.Correction() {
			if m.Request != "" {
				return bad("a correction names a request")
			}
			if err := ValidateText("reference", m.Evidence, true); err != nil {
				return err
			}
			if !m.Credit() {
				left, ok := c.explained[m.Incident]
				if i := m.Incident; !ok || c.Incidents[i-1].Account != l.Account || c.Incidents[i-1].Denom != l.Denom || left.LT(m.Amount) {
					return bad("a debit was corrected without an incident that explains it")
				}
				c.explained[m.Incident] = left.Sub(m.Amount)
			}
		} else if m.Kind != MovementKind_MOVEMENT_KIND_UNCLAIMED_MINT {
			proven := Movement{Account: m.Account, Denom: m.Denom, Kind: m.Kind, Request: m.Request, Evidence: m.Evidence + " " + m.Amount.String()}
			if !c.movements[proven] || m.Incident != 0 {
				return bad("a movement is not proven by its request")
			}
			delete(c.movements, proven)
		}
		if m.Credit() {
			at.Credited = at.Credited.Add(m.Amount)
		} else {
			at.Debited = at.Debited.Add(m.Amount)
		}
		if at.Expected().IsNegative() {
			return bad("the movements spend more than there was")
		}
		expected = append(expected, at.Expected())
	}
	if !l.Credited.Equal(at.Credited) || !l.Debited.Equal(at.Debited) {
		return bad("the totals are not those of the movements")
	}
	if !l.Held.Equal(sum(c.held, key)) || !l.InFlight.Equal(sum(c.inFlight, key)) {
		return bad("what is held or in flight is not what the requests have")
	}
	for _, s := range samples {
		if err := c.checkSample(s, key); err != nil {
			return err
		}
		if s.Movements >= uint64(len(expected)) || !s.Expected.Sub(s.Unconfirmed).Equal(expected[s.Movements]) {
			return bad("a sample expected something else")
		}
	}
	return nil
}

func add(sums map[LedgerKey]sdkmath.Int, key LedgerKey, amount sdkmath.Int) {
	sums[key] = sum(sums, key).Add(amount)
}

func sum(sums map[LedgerKey]sdkmath.Int, key LedgerKey) sdkmath.Int {
	if v, ok := sums[key]; ok {
		return v
	}
	return sdkmath.ZeroInt()
}

func (c *checker) checkOperations() error {
	seen := map[[2]string]bool{}
	for _, o := range c.Operations {
		if _, err := pledgeway.Address("signer", o.Signer); err != nil {
			return err
		}
		if err := pledgeway.ValidateID(o.OperationId, pledgeway.MaxOperationIDLength); err != nil {
			return err
		}
		key := [2]string{o.Signer, o.OperationId}
		if seen[key] || len(o.Digest) != 32 || o.Height < 0 {
			return invalid("operation %s of %s appears twice or is damaged", o.OperationId, o.Signer)
		}
		seen[key] = true
	}
	return nil
}
