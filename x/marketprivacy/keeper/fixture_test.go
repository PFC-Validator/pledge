package keeper_test

import (
	"crypto/rand"
	"testing"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	intents "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/marketapps/appstest"
	marketexecution "github.com/terra-money/core/v2/x/marketexecution/types"
	"github.com/terra-money/core/v2/x/marketprivacy/keeper"
	"github.com/terra-money/core/v2/x/marketprivacy/types"
)

const (
	sealed = "desk/sealed"
	buy    = marketexecution.Side_SIDE_BUY
	sell   = marketexecution.Side_SIDE_SELL
)

var (
	desk, alice, bob, carol, solver, gov = appstest.Desk, appstest.Alice, appstest.Bob, appstest.Carol, appstest.Solver, appstest.Gov

	// A round is 21 blocks long.
	terms = types.VenueTerms{CommitBlocks: 3, RevealBlocks: 3, SettleBlocks: 15, IntentType: appstest.OrderType, IntentVersion: 1}
)

type fixture struct {
	*appstest.Chain
}

func (f *fixture) msg() types.MsgServer     { return keeper.NewMsgServerImpl(f.Privacy) }
func (f *fixture) query() types.QueryServer { return keeper.NewQueryServerImpl(f.Privacy) }

// newFixture has an active sealed market in the first block of round 1.
func newFixture(t testing.TB) *fixture {
	t.Helper()
	f := &fixture{appstest.New(t)}
	f.Market(sealed)
	require.NoError(t, f.register(desk.Addr, sealed, terms))
	require.NoError(t, f.activate(gov, true))
	f.Block()
	require.Equal(t, types.Schedule{Round: 1, Phase: types.Phase_PHASE_COMMIT, RevealHeight: f.height() + 3, SettleHeight: f.height() + 6, EndHeight: f.height() + 21}, f.now())
	return f
}

func (f *fixture) height() int64 { return f.Ctx.BlockHeight() }

func (f *fixture) register(owner, market string, t types.VenueTerms) error {
	_, err := f.msg().RegisterVenue(f.Ctx, &types.MsgRegisterVenue{Owner: owner, Market: market, Terms: t})
	return err
}

func (f *fixture) activate(authority string, active bool) error {
	_, err := f.msg().SetVenueActive(f.Ctx, &types.MsgSetVenueActive{Authority: authority, Market: sealed, Active: active})
	return err
}

func (f *fixture) now() types.Schedule {
	f.Helper()
	res, err := f.query().Venue(f.Ctx, &types.QueryVenueRequest{Market: sealed})
	require.NoError(f, err)
	return res.Schedule
}

func (f *fixture) round(n uint64) types.Round {
	f.Helper()
	res, err := f.query().Round(f.Ctx, &types.QueryRoundRequest{Market: sealed, Number: n})
	require.NoError(f, err)
	return res.Round
}

// secret is what a trader keeps until the reveal.
type secret struct {
	trader    appstest.Account
	committer string
	round     uint64
	salt      []byte
	doc       intents.IntentDoc
}

// draft signs an order for the current round. Its reservation is made at once,
// which a careful trader would leave for the reveal.
func (f *fixture) draft(a appstest.Account, side marketexecution.Side, lots, price uint64) secret {
	f.Helper()
	now := f.now()
	salt := make([]byte, types.SaltSize)
	_, err := rand.Read(salt)
	require.NoError(f, err)
	return secret{a, a.Addr, now.Round, salt, f.Order(a, sealed, side, lots, price, now.EndHeight)}
}

func (f *fixture) commit(s secret) error {
	f.Helper()
	msg, err := types.Seal(s.doc, s.committer, sealed, s.round, s.salt)
	require.NoError(f, err)
	_, err = f.msg().Commit(f.Ctx, msg)
	return err
}

func (f *fixture) seal(a appstest.Account, side marketexecution.Side, lots, price uint64) secret {
	f.Helper()
	s := f.draft(a, side, lots, price)
	require.NoError(f, f.commit(s))
	return s
}

func (f *fixture) opening(s secret) *types.MsgReveal {
	f.Helper()
	return &types.MsgReveal{
		Sender: solver.Addr, Market: sealed, Round: s.round, Committer: s.committer, Salt: s.salt, Doc: s.doc,
		PublicKey: s.trader.Key.PubKey().Bytes(), Signature: f.Sign(s.trader, s.doc), SetDigest: f.round(s.round).SetDigest,
	}
}

func (f *fixture) try(msg *types.MsgReveal) error {
	_, err := f.msg().Reveal(f.Ctx, msg)
	return err
}

func (f *fixture) reveal(s secret) string {
	f.Helper()
	res, err := f.msg().Reveal(f.Ctx, f.opening(s))
	require.NoError(f, err)
	require.False(f, res.Existing)
	return res.IntentId
}

func (f *fixture) advance(round uint64, limit uint32) (*types.MsgAdvanceResponse, error) {
	return f.msg().Advance(f.Ctx, &types.MsgAdvance{Executor: solver.Addr, Market: sealed, Round: round, Limit: limit})
}

func (f *fixture) mustAdvance(round uint64) types.Round {
	f.Helper()
	res, err := f.advance(round, 0)
	require.NoError(f, err)
	return res.Round
}

// toReveal, toSettle and toNext go to the first block of a phase.
func (f *fixture) toReveal() { f.At(f.now().RevealHeight) }
func (f *fixture) toSettle() { f.At(f.now().SettleHeight) }
func (f *fixture) toNext()   { f.At(f.now().EndHeight) }

// finish loads and settles a round.
func (f *fixture) finish(round uint64) types.Round {
	f.Helper()
	f.toSettle()
	require.Equal(f, f.height(), f.mustAdvance(round).LoadedHeight)
	f.Block()
	return f.trade(round)
}

// trade settles a loaded round in as many batches as it takes.
func (f *fixture) trade(round uint64) types.Round {
	f.Helper()
	r := f.mustAdvance(round)
	for r.Batch == 0 {
		r = f.mustAdvance(round)
	}
	return r
}

// sound requires that every coin comes back when no round does anything more, and
// changes nothing.
func (f *fixture) sound() {
	f.Helper()
	now := f.Ctx
	defer func() { f.Ctx = now }()
	f.Ctx, _ = now.CacheContext()
	f.toNext()
	for _, r := range must(f.Privacy.ExportGenesis(f.Ctx)).Rounds {
		for f.round(r.Number).Removed < r.Commitments {
			f.mustAdvance(r.Number)
		}
	}
	f.Sound()
}

func (f *fixture) limitBatch(orders uint32) {
	f.Helper()
	params, err := f.Exec.Params.Get(f.Ctx)
	require.NoError(f, err)
	params.MaxBatchOrders = orders
	require.NoError(f, f.Exec.Params.Set(f.Ctx, params))
}

func (f *fixture) order(id string) marketexecution.Order {
	f.Helper()
	o, err := f.Exec.Orders.Get(f.Ctx, id)
	require.NoError(f, err)
	return o
}

func (f *fixture) got(round uint64, sequence uint64) types.Reveal {
	f.Helper()
	res, err := f.query().Reveals(f.Ctx, &types.QueryRevealsRequest{Market: sealed, Round: round})
	require.NoError(f, err)
	for _, r := range res.Reveals {
		if r.Sequence == sequence {
			return r
		}
	}
	require.Failf(f, "no reveal", "%d", sequence)
	return types.Reveal{}
}

func share(amount int64, bps uint32) int64 {
	return marketexecution.Share(sdkmath.NewInt(amount), bps).Int64()
}

func coin(denom string, amount int64) sdk.Coin { return sdk.NewInt64Coin(denom, amount) }
