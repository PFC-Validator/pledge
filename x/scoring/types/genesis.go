package types

import (
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/pledgeway"
)

// DefaultGenesis watches validators and scores nothing.
func DefaultGenesis() *GenesisState {
	return &GenesisState{Params: DefaultParams(), AllianceGauge: AllianceGauge{TotalWeight: sdkmath.LegacyZeroDec()}}
}

// ValidateValidator checks an operator address and its spelling.
func ValidateValidator(address string) (sdk.ValAddress, error) {
	a, err := sdk.ValAddressFromBech32(address)
	if err != nil {
		return nil, invalid("validator %.80q: %v", address, err)
	}
	if a.String() != address {
		return nil, invalid("the validator must be written as %s", a)
	}
	return a, nil
}

// Validate checks that the state fits together.
func (g GenesisState) Validate() error {
	if err := g.Params.Validate(); err != nil {
		return err
	}
	if g.State == nil {
		if len(g.Validators)+len(g.PoolRecords)+len(g.Periods)+len(g.ValidatorSnapshots)+len(g.PoolSnapshots)+len(g.Publications)+len(g.Ballots) > 0 {
			return invalid("there are records, and no state that they belong to")
		}
	} else if g.State.Period == 0 || g.State.NextHeight <= 0 {
		return invalid("the state has no period")
	}
	cards := map[string]Scorecard{}
	for _, c := range g.Scorecards {
		if err := c.Validate(g.Params); err != nil {
			return err
		}
		if _, ok := cards[c.Id]; ok || c.Revision == 0 {
			return invalid("scorecard %s is there twice or has no revision", c.Id)
		}
		cards[c.Id] = c
	}
	if len(cards) > int(g.Params.MaxScorecards) {
		return over("there are more than %d scorecards", g.Params.MaxScorecards)
	}
	if err := g.Pools.Validate(g.Params); err != nil {
		return err
	}
	if err := g.AllianceGauge.Validate(); err != nil {
		return err
	}
	if s := g.AllianceGauge.Scorecard; s != "" && cards[s].Kind != Kind_KIND_POOLS {
		return invalid("the alliance gauge needs a scorecard of pools")
	}
	seen := map[[2]string]bool{}
	for _, r := range g.Ratings {
		if err := r.Validate(); err != nil {
			return err
		}
		key := [2]string{r.Scorecard, r.Subject}
		if _, ok := cards[r.Scorecard]; !ok || seen[key] {
			return invalid("the rating of %.80q has no scorecard or is there twice", r.Subject)
		}
		seen[key] = true
	}
	return g.validateRecords(cards)
}

func (g GenesisState) validateRecords(cards map[string]Scorecard) error {
	running := uint64(0)
	if g.State != nil {
		running = g.State.Period
	}
	validators, pools := map[string]bool{}, map[string]bool{}
	for _, p := range g.Pools.Pools {
		pools[p.Id] = true
	}
	watched := map[string]bool{}
	for _, r := range g.Validators {
		if err := r.validate(running); err != nil {
			return err
		}
		if validators[r.Validator] {
			return invalid("validator %s has two records", r.Validator)
		}
		validators[r.Validator] = true
	}
	for _, r := range g.PoolRecords {
		if err := r.validate(running); err != nil {
			return err
		}
		if !pools[r.Pool] || watched[r.Pool] {
			return invalid("pool %s is not watched or has two records", r.Pool)
		}
		watched[r.Pool] = true
	}
	if g.State != nil && len(watched) != len(pools) {
		return invalid("a watched pool has no record")
	}
	last := uint64(0)
	for _, p := range g.Periods {
		if p.Period <= last || p.Period >= running {
			return invalid("period %d is out of order or not closed", p.Period)
		}
		last = p.Period
	}
	for _, s := range g.ValidatorSnapshots {
		if err := s.Record.validate(s.Period); err != nil || s.Period >= running {
			return invalid("the record of %.80q at the end of period %d is not valid", s.Record.Validator, s.Period)
		}
	}
	for _, s := range g.PoolSnapshots {
		if err := s.Record.validate(s.Period); err != nil || s.Period >= running {
			return invalid("the record of %.80q at the end of period %d is not valid", s.Record.Pool, s.Period)
		}
	}
	for _, p := range g.Publications {
		// Only the end of a scorecard is published before the period closes.
		x := p.Publication
		if card, ok := cards[x.Scorecard]; ok && card.Kind != x.Kind || x.Kind == Kind_KIND_UNSPECIFIED ||
			x.Period == 0 || x.Period > running || x.Period == running && len(p.Scores) > 0 {
			return invalid("a publication of %.80q does not belong to it or has no closed period", x.Scorecard)
		}
		for _, s := range p.Scores {
			if s.Subject == "" || s.Score > BasisPoints {
				return invalid("a score of %s is not valid", p.Publication.Scorecard)
			}
		}
	}
	for _, b := range g.Ballots {
		if _, err := ValidateValidator(b.Validator); err != nil {
			return err
		}
	}
	return nil
}

func (r ValidatorRecord) validate(period uint64) error {
	if _, err := ValidateValidator(r.Validator); err != nil {
		return err
	}
	if r.FirstPeriod == 0 || r.FirstPeriod > period || r.Votes > r.Proposals ||
		r.Commission.IsNil() || r.Commission.IsNegative() {
		return invalid("the record of %s does not add up", r.Validator)
	}
	return nil
}

func (r PoolRecord) validate(period uint64) error {
	if _, _, err := pledgeway.ParseRef(r.Pool, maxIDLength); err != nil {
		return err
	}
	if r.FirstPeriod == 0 || r.FirstPeriod > period || r.Readable > r.Samples {
		return invalid("the record of %s does not add up", r.Pool)
	}
	for _, v := range []sdkmath.Int{r.Depth, r.ShareValue, r.FirstShareValue, r.OpenDepth} {
		if v.IsNil() || v.IsNegative() {
			return invalid("the record of %s does not add up", r.Pool)
		}
	}
	return nil
}

// NewValidatorRecord starts the record of a validator.
func NewValidatorRecord(validator string, period uint64) ValidatorRecord {
	return ValidatorRecord{Validator: validator, FirstPeriod: period, Commission: sdkmath.LegacyZeroDec()}
}

// NewPoolRecord starts the record of a pool.
func NewPoolRecord(pool string, period uint64) PoolRecord {
	return PoolRecord{Pool: pool, FirstPeriod: period, Depth: sdkmath.ZeroInt(), ShareValue: sdkmath.ZeroInt(), FirstShareValue: sdkmath.ZeroInt(), OpenDepth: sdkmath.ZeroInt()}
}
