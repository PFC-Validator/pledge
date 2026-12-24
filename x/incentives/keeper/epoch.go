package keeper

import (
	"strconv"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	lptypes "github.com/terra-money/core/v2/x/alliancelp/types"
	"github.com/terra-money/core/v2/x/incentives/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// current returns a program after every cutoff that is due. Whatever changes a
// stake, a budget or a plan calls it first, so that the past is accounted for
// under the state it had.
func (k *Keeper) current(ctx sdk.Context, id string) (types.Program, error) {
	p, err := k.advance(ctx, id)
	if err != nil {
		return p, err
	}
	if n := p.Backlog(ctx.BlockHeight()); n > 0 {
		return p, errorsmod.Wrapf(pledgeway.ErrState, "program %s has %d more cutoffs to process: advance it first", id, n)
	}
	return p, nil
}

// advance processes the cutoffs that are due, up to the limit of one
// transaction.
func (k *Keeper) advance(ctx sdk.Context, id string) (types.Program, error) {
	p, err := k.GetProgram(ctx, id)
	if err != nil {
		return p, err
	}
	params, err := k.Params.Get(ctx)
	if err != nil {
		return p, err
	}
	due := min(p.Backlog(ctx.BlockHeight()), uint64(params.MaxAdvance))
	if due == 0 {
		return p, nil
	}
	gauges, err := k.gauges(ctx, id)
	if err != nil {
		return p, err
	}
	for range due {
		if err := k.cutoff(ctx, &p, gauges); err != nil {
			return p, err
		}
	}
	for _, g := range gauges {
		if err := k.setGauge(ctx, g); err != nil {
			return p, err
		}
	}
	return p, k.Programs.Set(ctx, id, p)
}

// cutoff ends the running epoch and starts the next.
func (k *Keeper) cutoff(ctx sdk.Context, p *types.Program, gauges []types.Gauge) error {
	height, _ := p.Cutoff()
	refunded := make(map[string]sdkmath.Int, len(p.Denoms))
	for i := range gauges {
		if err := k.accrue(ctx, *p, &gauges[i], height); err != nil {
			return err
		}
	}
	// Everything unearned is free before anything is set aside again.
	for d, denom := range p.Denoms {
		unearned := sdkmath.ZeroInt()
		for i := range gauges {
			unearned = unearned.Add(gauges[i].Streams[d].Close())
		}
		if _, err := k.budget(ctx, p.Id, denom, func(b *types.Budget) { refunded[denom] = b.Refund(unearned) }); err != nil {
			return err
		}
		if p.Epoch > 0 {
			if err := k.addRefund(ctx, *p, denom, refunded[denom]); err != nil {
				return err
			}
		}
	}
	p.Epoch++
	if p.NextPlan != nil && p.NextPlan.EffectiveHeight <= height {
		p.Plan, p.NextPlan = p.NextPlan, nil
	}
	if p.Epoch > p.Epochs {
		return nil
	}
	for d, denom := range p.Denoms {
		if err := k.reserve(ctx, *p, gauges, d, denom, height); err != nil {
			return err
		}
	}
	return nil
}

// reserve sets aside an epoch's reward in one denom, out of what is free.
func (k *Keeper) reserve(ctx sdk.Context, p types.Program, gauges []types.Gauge, d int, denom string, height int64) error {
	emission, reserved, shortfall := sdkmath.ZeroInt(), sdkmath.ZeroInt(), sdkmath.ZeroInt()
	if p.Plan != nil {
		emission = p.Plan.Emissions.AmountOf(denom)
	}
	if emission.IsPositive() {
		if _, err := k.budget(ctx, p.Id, denom, func(b *types.Budget) {
			available := sdkmath.MinInt(emission, b.Free)
			if p.Paused {
				available = sdkmath.ZeroInt()
			}
			shortfall = emission.Sub(available)
			weights := make([]uint32, len(p.Plan.Weights)+1)
			for i, w := range p.Plan.Weights {
				weights[i] = w.Bps
			}
			// The idle part comes last, so that a tie goes to a gauge.
			weights[len(p.Plan.Weights)] = p.Plan.IdleBps
			parts := lptypes.Apportion(available, weights)
			for i, w := range p.Plan.Weights {
				g := &gauges[w.Gauge-1]
				limit := w.Cap(denom)
				// What cannot be earned is not set aside.
				if g.Retired || !limit.IsPositive() || !parts[i].IsPositive() {
					continue
				}
				g.Streams[d].Open(parts[i], limit)
				reserved = reserved.Add(parts[i])
			}
			b.Free, b.Streaming = b.Free.Sub(reserved), b.Streaming.Add(reserved.Mul(types.Scale))
		}); err != nil {
			return err
		}
	}
	emit(ctx, types.EventEpochOpened, p.Id, "epoch", strconv.FormatUint(p.Epoch, 10), "height", strconv.FormatInt(height, 10),
		"denom", denom, "emission", emission.String(), "reserved", reserved.String(), "shortfall", shortfall.String())
	return k.Receipts.Set(ctx, collections.Join3(p.Id, p.Epoch, denom), types.EpochReceipt{
		Program: p.Id, Epoch: p.Epoch, Denom: denom, Height: height,
		Emission: emission, Shortfall: shortfall, Reserved: reserved, Refunded: sdkmath.ZeroInt(),
	})
}

func (k *Keeper) addRefund(ctx sdk.Context, p types.Program, denom string, amount sdkmath.Int) error {
	if amount.IsZero() {
		return nil
	}
	key := collections.Join3(p.Id, p.Epoch, denom)
	r, err := k.Receipts.Get(ctx, key)
	if err != nil {
		return err
	}
	r.Refunded = r.Refunded.Add(amount)
	return k.Receipts.Set(ctx, key, r)
}

// accrue streams a gauge's rewards up to a height of the running epoch.
func (k *Keeper) accrue(ctx sdk.Context, p types.Program, g *types.Gauge, height int64) error {
	if height <= g.Height {
		return nil
	}
	blocks := uint64(height - g.Height)
	g.Height = height
	for d, denom := range p.Denoms {
		earned := g.Streams[d].Accrue(g.Staked, blocks, p.EpochBlocks)
		if earned.IsZero() {
			continue
		}
		if _, err := k.budget(ctx, p.Id, denom, func(b *types.Budget) {
			b.Streaming, b.Owed = b.Streaming.Sub(earned), b.Owed.Add(earned)
		}); err != nil {
			return err
		}
	}
	return nil
}

// accrued returns a gauge with its streams up to this block. The program is
// current.
func (k *Keeper) accrued(ctx sdk.Context, p types.Program, id uint64) (types.Gauge, error) {
	g, err := k.gauge(ctx, p.Id, id)
	if err != nil {
		return g, err
	}
	return g, k.accrue(ctx, p, &g, ctx.BlockHeight())
}

// retire ends a gauge's rewards and returns what nobody earned.
func (k *Keeper) retire(ctx sdk.Context, p types.Program, id uint64) error {
	g, err := k.accrued(ctx, p, id)
	if err != nil {
		return err
	}
	g.Retired = true
	for d, denom := range p.Denoms {
		unearned, refunded := g.Streams[d].Close(), sdkmath.ZeroInt()
		if unearned.IsZero() {
			continue
		}
		if _, err := k.budget(ctx, p.Id, denom, func(b *types.Budget) { refunded = b.Refund(unearned) }); err != nil {
			return err
		}
		if err := k.addRefund(ctx, p, denom, refunded); err != nil {
			return err
		}
	}
	emit(ctx, types.EventGaugeRetired, p.Id, "gauge", strconv.FormatUint(id, 10))
	return k.setGauge(ctx, g)
}
