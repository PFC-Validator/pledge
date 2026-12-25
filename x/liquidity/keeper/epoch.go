package keeper

import (
	"errors"
	"fmt"
	"strconv"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	lptypes "github.com/terra-money/core/v2/x/alliancelp/types"
	"github.com/terra-money/core/v2/x/liquidity/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	scoringtypes "github.com/terra-money/core/v2/x/scoring/types"
)

// Tick does the next step of a mandate's epoch. The caller chooses the
// mandate and nothing else.
func (k *Keeper) Tick(ctx sdk.Context, msg *types.MsgTick) (types.Epoch, error) {
	var epoch types.Epoch
	if _, err := pledgeway.Address("signer", msg.Signer); err != nil {
		return epoch, err
	}
	params, err := k.Params.Get(ctx)
	if err != nil {
		return epoch, err
	}
	err = atomic(ctx, func(ctx sdk.Context) error {
		m, err := k.GetMandate(ctx, msg.Mandate)
		if err != nil {
			return err
		}
		t := &tick{k: k, m: &m, gas: params.MaxStepGas}
		if err := t.run(ctx); err != nil {
			return err
		}
		epoch = m.Epoch
		return k.Mandates.Set(ctx, m.Id, m)
	})
	return epoch, err
}

// tick is one step.
type tick struct {
	k   *Keeper
	m   *types.Mandate
	gas uint64
}

func (t *tick) run(ctx sdk.Context) error {
	m, height := t.m, ctx.BlockHeight()
	if m.Epoch.Phase == types.Phase_PHASE_CLOSED {
		if height < m.NextEpochHeight {
			return state("the next epoch of %s opens at %d", m.Id, m.NextEpochHeight)
		}
		t.open(ctx)
		return nil
	}
	if height <= m.Epoch.StepHeight {
		return state("%s had its step at %d", m.Id, height)
	}
	m.Epoch.StepHeight = height
	if height >= m.NextEpochHeight {
		return t.close(ctx, types.HeldOverrun)
	}
	switch m.Epoch.Phase {
	case types.Phase_PHASE_COLLECT:
		t.collect(ctx)
		return nil
	case types.Phase_PHASE_VALUE:
		return t.value(ctx)
	default:
		return t.rebalance(ctx)
	}
}

// open fixes the configuration and the plan of a new epoch.
func (t *tick) open(ctx sdk.Context) {
	m, height := t.m, ctx.BlockHeight()
	if m.Pending != nil && height >= m.Pending.EffectiveHeight {
		if err := t.k.applyConfig(ctx, m); err != nil {
			t.k.log(ctx, "a configuration cannot be applied yet", "mandate", m.Id, "error", err)
		}
	}
	if m.Config.Scorecard != "" {
		m.Plan, m.NextPlan = t.scoredPlan(ctx), nil
	}
	if n := m.NextPlan; n != nil && height >= n.EffectiveHeight && n.Usable() {
		m.Plan, m.NextPlan = n, nil
	}
	for _, p := range []**types.Plan{&m.Plan, &m.NextPlan} {
		if *p != nil && height >= (*p).ExpiresHeight {
			emit(ctx, types.EventPlanDropped, m.Id, "plan", number((*p).Id), "reason", "expired")
			*p = nil
		}
	}
	e := types.NewEpoch(m.Epoch.Number + 1)
	e.Phase, e.OpenedHeight, e.StepHeight = types.Phase_PHASE_COLLECT, height, height
	if m.Plan != nil {
		e.Plan = m.Plan.Id
	}
	m.Epoch = e
	m.NextEpochHeight = height + int64(m.Config.EpochBlocks)
	emit(ctx, types.EventEpochOpened, m.Id, "epoch", number(e.Number), "plan", number(e.Plan))
}

// scoredPlan makes the plan of one epoch out of the scores that were published
// last. Without scores for the mandate's own venues there is none, and then
// positions stay as they are.
func (t *tick) scoredPlan(ctx sdk.Context) *types.Plan {
	m, height := t.m, ctx.BlockHeight()
	published, scores, err := t.k.scores.ScoresAt(ctx, m.Config.Scorecard, height)
	byVenue := make(map[string]uint32, len(scores))
	for _, s := range scores {
		byVenue[s.Subject] = s.Score
	}
	if err == nil {
		venues := make([]string, len(m.Config.Positions))
		for i, p := range m.Config.Positions {
			venues[i] = p.Venue
		}
		err = scoringtypes.Usable(byVenue, venues)
	}
	if err != nil {
		emit(ctx, types.EventScoresNotUsed, m.Id, "scorecard", m.Config.Scorecard, "reason", err.Error())
		return nil
	}
	bands := make([]scoringtypes.Band, len(m.Config.Positions))
	for i, p := range m.Config.Positions {
		bands[i] = scoringtypes.Band{Score: byVenue[p.Venue], Min: p.MinBps, Max: p.MaxBps}
	}
	plan := &types.Plan{
		Id: m.NextPlanId, Strategist: m.Config.Strategist, EffectiveHeight: height,
		ExpiresHeight: height + int64(m.Config.EpochBlocks), ScorePeriod: published.Period,
	}
	for i, bps := range scoringtypes.DivideBps(types.BasisPoints-m.Config.ScoreIdleBps, bands) {
		plan.Targets = append(plan.Targets, types.Target{Venue: m.Config.Positions[i].Venue, Bps: bps})
	}
	m.NextPlanId++
	return plan
}

func (k *Keeper) log(ctx sdk.Context, msg string, args ...any) {
	ctx.Logger().With("module", "x/"+types.ModuleName).Info(msg, args...)
}

// next moves on to the next position, and to the next phase after the last.
func (t *tick) next(after types.Phase) {
	e := &t.m.Epoch
	e.Cursor++
	if int(e.Cursor) >= len(t.m.Config.Positions) {
		e.Phase, e.Cursor = after, 0
	}
}

// exhausted is the refusal of a limit that leaves no room for a move. The rest
// waits for a later epoch, and that is no failure.
type exhausted struct{ error }

func (e exhausted) Unwrap() error { return e.error }

// failed records a step that could not be done. The error's text is only in
// the log, because it may differ between nodes.
func (t *tick) failed(ctx sdk.Context, step, venue string, err error) {
	event := types.EventStepDeferred
	if !errors.As(err, new(exhausted)) {
		event = types.EventStepFailed
		t.m.Epoch.Failures++
	}
	t.k.log(ctx, "a step was not done", "mandate", t.m.Id, "step", step, "venue", venue, "error", err)
	codespace, code, _ := errorsmod.ABCIInfo(err, false)
	emit(ctx, event, t.m.Id, "epoch", number(t.m.Epoch.Number), "step", step, "venue", venue,
		"codespace", codespace, "code", number(uint64(code)))
}

// collect takes the fees of one position. It needs no plan and no strategist
// unless the fees have to be burned out of the shares, and then the pool has
// to pass the same check as for any other withdrawal.
func (t *tick) collect(ctx sdk.Context) {
	k, m := t.k, t.m
	venue := m.Config.Positions[m.Epoch.Cursor].Venue
	err := isolated(ctx, t.gas, func(ctx sdk.Context) error {
		p, err := k.book.GetPosition(ctx, m.Id, venue)
		if err != nil || !p.Shares.IsPositive() && !p.FeesOwed {
			return err
		}
		pool, err := k.book.GetPool(ctx, venue)
		if err != nil {
			return err
		}
		if pool.FeeMode == lptypes.FeeMode_FEE_MODE_NONE {
			return nil
		}
		if pool.FeeMode != lptypes.FeeMode_FEE_MODE_CLAIMABLE {
			marks, _, err := k.marks(ctx, *m)
			if err != nil {
				return err
			}
			if err := t.converged(ctx, portfolio{marks: marks}, pool); err != nil {
				return err
			}
		}
		return atomic(ctx, func(ctx sdk.Context) error {
			harvests, err := k.book.Collect(ctx, m.Id, venue)
			// The last fees of a position that is empty will not grow.
			if err != nil || len(harvests) == 0 || !p.Shares.IsPositive() {
				return err
			}
			for _, h := range harvests {
				if m.Config.Counts(h.Denom, h.Amount) {
					return nil
				}
			}
			return errTooSmall
		})
	})
	if err != nil && !errorsmod.IsOf(err, errTooSmall) {
		t.failed(ctx, "collect", venue, err)
	}
	t.next(types.Phase_PHASE_VALUE)
}

// errTooSmall undoes a collection that is not worth it yet.
var errTooSmall = errorsmod.Wrap(pledgeway.ErrLimit, "the fees are below min_harvest")

// converged refuses a pool whose price is too far from the oracle's.
func (t *tick) converged(ctx sdk.Context, p portfolio, pool lptypes.Pool) error {
	return t.k.limit(ctx, *t.m, t.m.Id, expected.LimitDivergence, p.divergence(pool))
}

// hold returns why nothing may be moved now.
func (t *tick) hold(ctx sdk.Context) (string, error) {
	a, err := t.k.book.GetAccount(ctx, t.m.Id)
	if err != nil {
		return "", err
	}
	switch p := t.m.Plan; {
	case a.State != lptypes.AccountState_ACCOUNT_STATE_OPEN:
		return types.HeldWindingDown, nil
	case t.m.Stopped():
		return types.HeldStopped, nil
	case p == nil || p.Id != t.m.Epoch.Plan || ctx.BlockHeight() >= p.ExpiresHeight:
		return types.HeldNoPlan, nil
	}
	return "", nil
}

// value measures the account once. It is part of the receipt even when
// nothing may be moved.
func (t *tick) value(ctx sdk.Context) error {
	e := &t.m.Epoch
	p, ok, err := t.portfolio(ctx)
	if err != nil || !ok {
		return err
	}
	e.Value, e.Base, e.Held = p.total, p.total, p.total
	if t.m.Closing != nil {
		if e.Held, err = t.k.held(ctx, *t.m, p); err != nil {
			return err
		}
	}
	reason, err := t.hold(ctx)
	if err != nil {
		return err
	}
	if reason != "" {
		return t.close(ctx, reason)
	}
	e.Phase, e.Cursor = types.Phase_PHASE_REDUCE, 0
	return nil
}

// portfolio values the account. Without every price the epoch waits, and in
// the end it closes.
func (t *tick) portfolio(ctx sdk.Context) (portfolio, bool, error) {
	var p portfolio
	err := isolated(ctx, t.gas, func(ctx sdk.Context) (err error) {
		p, err = t.k.valuation(ctx, *t.m)
		return err
	})
	if err == nil {
		t.m.Epoch.Simulated = t.m.Epoch.Simulated || p.simulated
		return p, true, nil
	}
	t.failed(ctx, "value", "", err)
	t.m.Epoch.Attempts++
	if t.m.Epoch.Attempts >= types.MaxAttempts {
		return p, false, t.close(ctx, types.HeldNoMark)
	}
	return p, false, nil
}

// rebalance checks everything again and does at most one effect.
func (t *tick) rebalance(ctx sdk.Context) error {
	m, e := t.m, &t.m.Epoch
	reason, err := t.hold(ctx)
	if err != nil {
		return err
	}
	if reason != "" {
		return t.close(ctx, reason)
	}
	p, ok, err := t.portfolio(ctx)
	if err != nil || !ok {
		return err
	}
	e.Base = sdkmath.MinInt(e.Base, p.total)

	step, do := "reduce", t.reduce
	if e.Phase == types.Phase_PHASE_INCREASE {
		step, do = "increase", t.increase
	}
	i := int(e.Cursor)
	// The step changes the epoch, and a failure must leave no trace of that.
	before, moved := *e, false
	err = isolated(ctx, t.gas, func(ctx sdk.Context) (err error) {
		moved, err = do(ctx, p, i)
		return err
	})
	if err != nil {
		*e = before
		t.failed(ctx, step, m.Config.Positions[i].Venue, err)
	}
	if err == nil && moved {
		e.Effects++
		return nil
	}
	if e.Phase == types.Phase_PHASE_REDUCE {
		t.next(types.Phase_PHASE_INCREASE)
		return nil
	}
	if t.next(types.Phase_PHASE_CLOSED); e.Phase == types.Phase_PHASE_CLOSED {
		return t.close(ctx, "")
	}
	return nil
}

// away returns how far a position is above its target, or below it, when it is
// outside the tolerance.
func (t *tick) away(p portfolio, i int) (above, below sdkmath.Int) {
	c, zero := t.m.Config, sdkmath.ZeroInt()
	bps, value := int64(t.m.Plan.Targets[i].Bps), p.positions[i].value
	target := types.Part(p.total, sdkmath.NewInt(bps), sdkmath.NewInt(types.BasisPoints))
	share, tolerance := value.MulRaw(types.BasisPoints), int64(c.ToleranceBps)
	switch {
	case share.GT(p.total.MulRaw(bps + tolerance)):
		return value.Sub(target), zero
	case share.LT(p.total.MulRaw(bps - tolerance)):
		return zero, target.Sub(value)
	}
	return zero, zero
}

// fresh is the value of coins that did not count as turnover in this epoch yet.
func (t *tick) fresh(p portfolio, coins sdk.Coins) sdkmath.Int {
	total := sdkmath.ZeroInt()
	for _, c := range coins {
		c.Amount = sdkmath.MaxInt(c.Amount.Sub(t.m.Epoch.Moved.AmountOf(c.Denom)), sdkmath.ZeroInt())
		total = total.Add(p.value(c))
	}
	return total
}

// use takes coins out of what already counted.
func (t *tick) use(coins sdk.Coins) {
	e := &t.m.Epoch
	for _, c := range coins {
		if n := sdkmath.MinInt(c.Amount, e.Moved.AmountOf(c.Denom)); n.IsPositive() {
			e.Moved = e.Moved.Sub(sdk.NewCoin(c.Denom, n))
		}
	}
}

// allowed checks a move's own size and the epoch's turnover with it.
func (t *tick) allowed(ctx sdk.Context, size, turnover sdkmath.Int) error {
	if err := t.k.limit(ctx, *t.m, t.m.Id, expected.LimitTrade, size); err != nil {
		return err
	}
	return t.k.limit(ctx, *t.m, t.m.Id, expected.LimitTurnover, types.Bps(t.m.Epoch.Turnover.Add(turnover), t.m.Epoch.Base))
}

// reduce withdraws in kind from a position above its target.
func (t *tick) reduce(ctx sdk.Context, p portfolio, i int) (bool, error) {
	m, h := t.m, p.positions[i]
	above, _ := t.away(p, i)
	if above.LT(m.Config.MinTrade) || above.IsZero() {
		return false, nil
	}
	if err := t.converged(ctx, p, h.pool); err != nil {
		return false, err
	}
	size, refusal := largest(above, func(v sdkmath.Int) error { return t.allowed(ctx, v, v) })
	if size.LT(m.Config.MinTrade) {
		return false, exhausted{refusal}
	}
	shares := types.Part(h.shares, size, h.value)
	if !shares.IsPositive() {
		return false, nil
	}
	venue := m.Config.Positions[i].Venue
	got, err := t.k.book.Withdraw(ctx, m.Id, venue, shares)
	if err != nil {
		return false, err
	}
	m.Epoch.Turnover = m.Epoch.Turnover.Add(size)
	m.Epoch.Moved = m.Epoch.Moved.Add(got...)
	t.done(ctx, "withdraw", venue, sdkmath.ZeroInt(), "shares", shares.String(), "received", got.String(), "value", size.String())
	return true, nil
}

func (t *tick) done(ctx sdk.Context, step, venue string, cost sdkmath.Int, attrs ...string) {
	t.m.Epoch.Cost = t.m.Epoch.Cost.Add(cost)
	emit(ctx, types.EventStepDone, t.m.Id, append([]string{
		"epoch", number(t.m.Epoch.Number), "plan", number(t.m.Epoch.Plan), "step", step, "venue", venue, "cost", cost.String(),
	}, attrs...)...)
}

// move names the next effect for the book. The strategist signed for it with
// the plan, or the owner did by letting the scores decide. Whoever sends the tick decides nothing, so a restriction on that
// wallet must not make a step fail either.
func (t *tick) move(venue string) expected.LiquidityMove {
	return expected.LiquidityMove{
		Account: t.m.Id, Venue: venue, Operation: fmt.Sprintf("%d-%d", t.m.Epoch.Number, t.m.Epoch.Effects),
		Principal: t.m.Config.Strategist, Signer: t.m.Config.Strategist,
	}
}

// parts is a value in a pool's own ratio.
func parts(pool lptypes.Pool, fair, value sdkmath.Int) sdk.Coins {
	var out sdk.Coins
	for _, r := range pool.Reserves {
		out = out.Add(sdk.NewCoin(r.Denom, types.Part(r.Amount, value, fair)))
	}
	return out
}

// increase brings a position closer to its target. It provides when enough of
// both assets is idle, and otherwise trades for the one that is short.
func (t *tick) increase(ctx sdk.Context, p portfolio, i int) (bool, error) {
	k, m, pool := t.k, t.m, p.positions[i].pool
	venue := m.Config.Positions[i].Venue
	_, below := t.away(p, i)
	want := sdkmath.MinInt(below, p.idleValue)
	if want.LT(m.Config.MinTrade) || want.IsZero() {
		return false, nil
	}
	if err := t.converged(ctx, p, pool); err != nil {
		return false, err
	}
	fair, scope := p.fair(pool), lptypes.PositionScope(m.Id, venue)
	size, refusal := largest(want, func(v sdkmath.Int) error {
		coins := parts(pool, fair, v)
		if err := t.allowed(ctx, v, t.fresh(p, coins)); err != nil {
			return err
		}
		if err := k.limit(ctx, *m, scope, expected.LimitWeight, types.Bps(p.positions[i].value.Add(v), p.total)); err != nil {
			return err
		}
		for _, c := range coins {
			if err := k.fits(ctx, *m, scope, expected.ActionProvide, venue, c); err != nil {
				return err
			}
		}
		return nil
	})
	if size.LT(m.Config.MinTrade) {
		return false, exhausted{refusal}
	}
	need := parts(pool, fair, size)
	ready := size
	for _, r := range pool.Reserves {
		ready = sdkmath.MinInt(ready, types.Part(fair, p.idle[r.Denom], r.Amount))
	}
	// A trade never brings in exactly what was asked for, so more than half is
	// good enough.
	if ready.MulRaw(2).LT(size) {
		return true, t.convert(ctx, p, pool, need)
	}
	coins := parts(pool, fair, ready)
	lot, err := k.book.Provide(ctx, t.move(venue), coins)
	if err != nil {
		return false, err
	}
	charge := t.fresh(p, lot.Provided)
	m.Epoch.Turnover = m.Epoch.Turnover.Add(charge)
	t.use(lot.Provided)
	t.done(ctx, "provide", venue, sdkmath.ZeroInt(), "lot", number(lot.Lot), "provided", sdk.Coins(lot.Provided).String(),
		"value", p.values(lot.Provided).String())
	return true, nil
}

// convert buys the asset that is short, from the nearest one of which there is
// more than needed. When no venue trades the two, it goes one trade closer.
func (t *tick) convert(ctx sdk.Context, p portfolio, pool lptypes.Pool, need sdk.Coins) error {
	k, m := t.k, t.m
	short, missing := "", sdkmath.ZeroInt()
	for _, r := range pool.Reserves {
		lack := need.AmountOf(r.Denom).Sub(p.idle[r.Denom])
		if !lack.IsPositive() {
			continue
		}
		if v := p.value(sdk.NewCoin(r.Denom, lack)); short == "" || v.GT(missing) {
			short, missing = r.Denom, v
		}
	}
	source, target, venue, err := t.route(ctx, p, short, need)
	if err != nil {
		return err
	}
	route, err := k.book.GetPool(ctx, venue)
	if err != nil {
		return err
	}
	if err := t.converged(ctx, p, route); err != nil {
		return err
	}
	spare := p.idle[source].Sub(need.AmountOf(source))
	most := sdkmath.MinInt(missing, p.value(sdk.NewCoin(source, spare)))
	coin := func(v sdkmath.Int) sdk.Coin { return sdk.NewCoin(source, p.marks[source].Amount(v)) }
	size, refusal := largest(most, func(v sdkmath.Int) error {
		c := coin(v)
		if err := t.allowed(ctx, v, t.fresh(p, sdk.Coins{c})); err != nil {
			return err
		}
		return k.fits(ctx, *m, m.Id, expected.ActionConvert, venue, c)
	})
	if refusal == nil {
		refusal = errorsmod.Wrapf(pledgeway.ErrInsufficient, "too little %s to trade", source)
	}
	if size.LT(m.Config.MinTrade) {
		return exhausted{refusal}
	}
	// A pool that is too shallow for the whole may take a part of it.
	for ; size.GTE(m.Config.MinTrade) && coin(size).IsPositive(); size = size.QuoRaw(4) {
		in, before := coin(size), m.Epoch
		if refusal = atomic(ctx, func(ctx sdk.Context) error { return t.trade(ctx, p, venue, in, target) }); refusal == nil {
			return nil
		}
		m.Epoch = before
	}
	return refusal
}

// trade sells a coin and judges the result by the oracle's prices.
func (t *tick) trade(ctx sdk.Context, p portfolio, venue string, in sdk.Coin, denom string) error {
	k, m := t.k, t.m
	move := t.move(venue)
	got, err := k.book.Convert(ctx, move, in, denom)
	if err != nil {
		return err
	}
	paid := p.value(in)
	// The unit is coarse next to some amounts, so what was got is rounded down.
	cost := sdkmath.MaxInt(paid.Sub(p.value(got)), sdkmath.ZeroInt())
	if !paid.IsPositive() {
		return errorsmod.Wrapf(pledgeway.ErrInsufficient, "%s has no value to judge a trade by", in)
	}
	if err := k.limit(ctx, *m, m.Id, expected.LimitSlippage, types.Bps(cost, paid)); err != nil {
		return err
	}
	if cost.IsPositive() {
		operation := types.ModuleName + "/cost/" + m.Id + "/" + move.Operation
		if err := expected.AuthorizeLiquidity(ctx, k.policy, rebalancing(*m, m.Id, expected.LimitCost, cost, operation), false); err != nil {
			return err
		}
	}
	m.Epoch.Turnover = m.Epoch.Turnover.Add(t.fresh(p, sdk.Coins{in}))
	t.use(sdk.Coins{in})
	m.Epoch.Moved = m.Epoch.Moved.Add(got)
	t.done(ctx, "convert", venue, cost, "sold", in.String(), "bought", got.String(), "value", paid.String())
	return nil
}

// route searches from the asset that is short to the nearest one with a
// surplus, and returns the trade that uses that one.
func (t *tick) route(ctx sdk.Context, p portfolio, short string, need sdk.Coins) (source, target, venue string, err error) {
	seen, queue := map[string]bool{short: true}, []string{short}
	for len(queue) > 0 {
		to := queue[0]
		queue = queue[1:]
		for _, id := range t.m.Config.Routes {
			v, err := t.k.book.GetVenue(ctx, id)
			if err != nil {
				return "", "", "", err
			}
			from := v.Denoms[0]
			if from == to {
				from = v.Denoms[1]
			} else if v.Denoms[1] != to {
				continue
			}
			if seen[from] {
				continue
			}
			seen[from] = true
			spare := p.idle[from].Sub(need.AmountOf(from))
			if spare.IsPositive() && p.value(sdk.NewCoin(from, spare)).GTE(t.m.Config.MinTrade) {
				return from, to, id, nil
			}
			queue = append(queue, from)
		}
	}
	return "", "", "", errorsmod.Wrapf(pledgeway.ErrInsufficient, "no route brings more %s", short)
}

// close ends the epoch and writes its receipt.
func (t *tick) close(ctx sdk.Context, reason string) error {
	m, e := t.m, &t.m.Epoch
	e.Phase, e.Cursor, e.ClosedHeight, e.HeldReason = types.Phase_PHASE_CLOSED, 0, ctx.BlockHeight(), reason
	m.Closing = nil
	if err := isolated(ctx, t.gas, func(ctx sdk.Context) error {
		c, err := t.k.composition(ctx, *m)
		if err == nil {
			m.Closing = &c
		}
		return err
	}); err != nil {
		t.k.log(ctx, "the next epoch has nothing to compare with", "mandate", m.Id, "error", err)
	}
	emit(ctx, types.EventEpochClosed, m.Id, "epoch", number(e.Number), "plan", number(e.Plan), "held_reason", reason,
		"value", e.Value.String(), "held", e.Held.String(), "turnover", e.Turnover.String(), "cost", e.Cost.String(),
		"failures", strconv.FormatUint(uint64(e.Failures), 10), "simulated", strconv.FormatBool(e.Simulated))
	return t.k.Receipts.Set(ctx, collections.Join(m.Id, e.Number), types.Receipt{Mandate: m.Id, Epoch: *e})
}
