package keeper_test

import (
	"testing"

	"github.com/cosmos/cosmos-sdk/types/query"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/terra-money/core/v2/x/marketapps/appstest"
	marketexecution "github.com/terra-money/core/v2/x/marketexecution/types"
	"github.com/terra-money/core/v2/x/marketprivacy/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

func TestGenesisRefusesWhatCannotBe(t *testing.T) {
	f := newFixture(t)
	a, b := f.seal(alice, buy, 5, 100), f.seal(bob, sell, 5, 100)
	f.toReveal()
	f.reveal(a)
	f.reveal(b)
	f.toSettle()
	f.mustAdvance(1)
	good := func() types.GenesisState { return *must(f.Privacy.ExportGenesis(f.Ctx)) }
	check := func(g types.GenesisState) error {
		if err := g.Validate(); err != nil {
			return err
		}
		return g.CheckDigests(appstest.ChainID)
	}
	require.NoError(t, check(good()))
	for name, spoil := range map[string]func(g *types.GenesisState){
		"params":                func(g *types.GenesisState) { g.Params.MaxStep = 0 },
		"venue twice":           func(g *types.GenesisState) { g.Venues = append(g.Venues, g.Venues[0]) },
		"venue never started":   func(g *types.GenesisState) { g.Venues[0].StartHeight = 0 },
		"no venue":              func(g *types.GenesisState) { g.Venues = nil },
		"round twice":           func(g *types.GenesisState) { g.Rounds = append(g.Rounds, g.Rounds[0]) },
		"no round":              func(g *types.GenesisState) { g.Rounds = nil },
		"huge round":            func(g *types.GenesisState) { g.Rounds[0].Number = 1 << 60 },
		"too many reveals":      func(g *types.GenesisState) { g.Rounds[0].Reveals = 3 },
		"uncounted load":        func(g *types.GenesisState) { g.Rounds[0].LoadedBuys = 0 },
		"batch without load":    func(g *types.GenesisState) { g.Rounds[0].Batch, g.Rounds[0].LoadedHeight = 1, 0 },
		"load without orders":   func(g *types.GenesisState) { g.Rounds[0].LastSequence = 0 },
		"price without load":    func(g *types.GenesisState) { g.Rounds[0].Price, g.Rounds[0].LoadedHeight = 1, 0 },
		"batches without price": func(g *types.GenesisState) { g.Rounds[0].Batches = 1 },
		"batch without batches": func(g *types.GenesisState) { g.Rounds[0].Batch, g.Rounds[0].Price = 1, 1 },
		"price and search":      func(g *types.GenesisState) { g.Rounds[0].Price, g.Rounds[0].Search = 1, &marketexecution.PriceSearch{} },
		"impossible search":     func(g *types.GenesisState) { g.Rounds[0].Search = &marketexecution.PriceSearch{Bid: 1, Ask: 2} },
		"missing commitment":    func(g *types.GenesisState) { g.Commitments = g.Commitments[1:] },
		"commitment twice":      func(g *types.GenesisState) { g.Commitments = append(g.Commitments, g.Commitments[0]) },
		"changed commitment":    func(g *types.GenesisState) { g.Commitments[0].Hash[0]++ },
		"short commitment":      func(g *types.GenesisState) { g.Commitments[0].Hash = nil },
		"changed committer":     func(g *types.GenesisState) { g.Commitments[0].Committer = carol.Addr },
		"changed set digest":    func(g *types.GenesisState) { g.Rounds[0].SetDigest[0]++ },
		"missing reveal":        func(g *types.GenesisState) { g.Reveals = g.Reveals[1:] },
		"reveal twice":          func(g *types.GenesisState) { g.Reveals[1] = g.Reveals[0] },
		"changed order":         func(g *types.GenesisState) { g.Reveals[0].Doc.Nonce = "x" },
		"changed rank":          func(g *types.GenesisState) { g.Reveals[0].Rank++ },
		"changed state":         func(g *types.GenesisState) { g.Reveals[0].State = types.RevealState_REVEAL_STATE_WAITING },
		"drop without reason":   func(g *types.GenesisState) { g.Reveals[0].State = types.RevealState_REVEAL_STATE_DROPPED },
		"reveal out of nowhere": func(g *types.GenesisState) { g.Reveals[0].Sequence = 9 },
	} {
		t.Run(name, func(t *testing.T) {
			g := good()
			spoil(&g)
			require.Error(t, check(g))
		})
	}
	// A chain without the market cannot take it.
	other := appstest.New(t)
	other.Refused(pledgeway.ErrNotFound, func() error { return other.Privacy.InitGenesis(other.Ctx, good()) })
}

func TestQueries(t *testing.T) {
	f := newFixture(t)
	for range 5 {
		f.seal(alice, buy, 1, 100)
	}
	page := &query.PageRequest{Limit: 2, CountTotal: true}
	var seen []uint64
	for {
		res, err := f.query().Commitments(f.Ctx, &types.QueryCommitmentsRequest{Market: sealed, Round: 1, Pagination: page})
		require.NoError(t, err)
		require.LessOrEqual(t, len(res.Commitments), 2)
		for _, c := range res.Commitments {
			seen = append(seen, c.Sequence)
		}
		if page.Key = res.Pagination.NextKey; page.Key == nil {
			break
		}
	}
	require.Equal(t, []uint64{1, 2, 3, 4, 5}, seen)

	venues, err := f.query().Venues(f.Ctx, &types.QueryVenuesRequest{})
	require.NoError(t, err)
	require.Len(t, venues.Venues, 1)
	profiles, err := f.query().Profiles(f.Ctx, &types.QueryProfilesRequest{})
	require.NoError(t, err)
	require.Len(t, profiles.Profiles, 2)
	for _, p := range profiles.Profiles {
		require.NotEmpty(t, p.Disclosures)
		require.NotEmpty(t, p.Unprotected)
	}
	_, err = f.query().Venue(f.Ctx, &types.QueryVenueRequest{Market: appstest.Market})
	require.Equal(t, codes.NotFound, status.Code(err))
	_, err = f.query().Round(f.Ctx, &types.QueryRoundRequest{Market: sealed, Number: 2})
	require.Equal(t, codes.NotFound, status.Code(err))
	_, err = f.query().Round(f.Ctx, nil)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
}
