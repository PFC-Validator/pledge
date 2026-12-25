package expected

import (
	sdk "github.com/cosmos/cosmos-sdk/types"

	scoring "github.com/terra-money/core/v2/x/scoring/types"
)

// Scores is x/scoring.
type Scores interface {
	// CheckScorecard refuses a scorecard that does not exist or scores
	// something else.
	CheckScorecard(ctx sdk.Context, id string, kind scoring.Kind) error
	// ScoresAt returns the last publication at or before a height and its
	// lines, in the order of the subjects. It returns pledgeway.ErrNotFound
	// when there is none, and pledgeway.ErrHeld when it scores nobody.
	ScoresAt(ctx sdk.Context, id string, height int64) (scoring.Publication, []scoring.Score, error)
}
