// Package scoringtest has scores for the tests of the modules that use them.
package scoringtest

import (
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/scoring/types"
)

// Scores are publications that a test writes itself.
type Scores struct {
	kinds map[string]types.Kind
	all   []published
}

type published struct {
	types.Publication
	scores []types.Score
}

// New has no scorecards.
func New() *Scores { return &Scores{kinds: map[string]types.Kind{}} }

// Card adds a scorecard.
func (s *Scores) Card(id string, kind types.Kind) { s.kinds[id] = kind }

// Remove ends a scorecard. Its publications stay for work that is late.
func (s *Scores) Remove(id string) { delete(s.kinds, id) }

// Publish adds a publication. Heights must rise.
func (s *Scores) Publish(card string, height int64, scores ...types.Score) {
	p := published{Publication: types.Publication{Scorecard: card, Period: uint64(len(s.all) + 1), Height: height, Kind: s.kinds[card]}, scores: scores}
	for _, x := range scores {
		if x.Score > 0 {
			p.Scored++
		}
	}
	s.all = append(s.all, p)
}

// CheckScorecard implements expected.Scores.
func (s *Scores) CheckScorecard(_ sdk.Context, id string, kind types.Kind) error {
	switch k, ok := s.kinds[id]; {
	case !ok:
		return errorsmod.Wrapf(pledgeway.ErrNotFound, "scorecard %s", id)
	case k != kind:
		return errorsmod.Wrapf(pledgeway.ErrState, "scorecard %s is of %s", id, k)
	}
	return nil
}

// ScoresAt implements expected.Scores.
func (s *Scores) ScoresAt(_ sdk.Context, id string, height int64) (types.Publication, []types.Score, error) {
	for i := len(s.all) - 1; i >= 0; i-- {
		p := s.all[i]
		if p.Scorecard != id || p.Height > height {
			continue
		}
		if p.Scored == 0 {
			return p.Publication, nil, errorsmod.Wrapf(pledgeway.ErrHeld, "nobody has a score on %s", id)
		}
		return p.Publication, p.scores, nil
	}
	return types.Publication{}, nil, errorsmod.Wrapf(pledgeway.ErrNotFound, "scores of %s", id)
}
