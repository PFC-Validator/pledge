package types

// BasisPoints is the whole of a weight, a mark or a score.
const BasisPoints = 10_000

const (
	maxBlocks  = 100_000_000
	maxPeriods = 1_000
	// maxRecords bounds what the end of a period can have to read.
	maxRecords   = 100_000
	maxSampleGas = 50_000_000
)

// DefaultParams publishes about once a day, with blocks of six seconds, and
// keeps a quarter of a year.
func DefaultParams() Params {
	return Params{
		PeriodBlocks: 14_400, SampleBlocks: 5, SampleGas: 3_000_000,
		MaxScorecards: 8, MaxPools: 32, MaxLookbackPeriods: 90, KeepPeriods: 120,
		MaxRatingBlocks: 1_300_000,
	}
}

// Validate keeps the work of a block and the history within bounds.
func (p Params) Validate() error {
	switch {
	case p.PeriodBlocks == 0 || p.PeriodBlocks > maxBlocks:
		return invalid("period_blocks must be 1 to %d", maxBlocks)
	case p.SampleBlocks == 0 || p.SampleBlocks > p.PeriodBlocks:
		return invalid("sample_blocks must be 1 to period_blocks")
	case p.SampleGas == 0 || p.SampleGas > maxSampleGas:
		return invalid("sample_gas must be 1 to %d", maxSampleGas)
	case p.MaxScorecards == 0 || p.MaxScorecards > 32:
		return invalid("max_scorecards must be 1 to 32")
	case p.MaxPools == 0 || p.MaxPools > 200:
		return invalid("max_pools must be 1 to 200")
	case p.MaxLookbackPeriods == 0 || p.MaxLookbackPeriods > maxPeriods:
		return invalid("max_lookback_periods must be 1 to %d", maxPeriods)
	case p.KeepPeriods == 0 || p.KeepPeriods > maxPeriods:
		return invalid("keep_periods must be 1 to %d", maxPeriods)
	case uint64(p.MaxPools)*uint64(p.MaxLookbackPeriods)*uint64(p.MaxScorecards) > maxRecords:
		return invalid("max_pools, max_lookback_periods and max_scorecards must multiply to at most %d", maxRecords)
	case p.MaxRatingBlocks == 0 || p.MaxRatingBlocks > maxBlocks:
		return invalid("max_rating_blocks must be 1 to %d", maxBlocks)
	}
	return nil
}
