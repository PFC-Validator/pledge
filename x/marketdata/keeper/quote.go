package keeper

import (
	"context"
	"errors"
	"slices"

	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	liquidstaking "github.com/terra-money/core/v2/x/liquidstaking/types"
	"github.com/terra-money/core/v2/x/marketdata/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// Quote implements expected.MarketData.
func (k *Keeper) Quote(ctx sdk.Context, ref types.Ref, sellBase bool, amountIn sdkmath.Int) (types.Quote, error) {
	s, err := get(ctx, k.Sources, "source", ref)
	if err != nil {
		return types.Quote{}, err
	}
	x := s.GetExecutable()
	if x == nil {
		return types.Quote{}, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "source %s has a value and gives no quotes", s.Id)
	}
	if amountIn.IsNil() || !amountIn.IsPositive() || amountIn.GT(types.MaxAmount) {
		return types.Quote{}, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "amount_in must be positive")
	}
	zero := sdkmath.ZeroInt()
	q := types.Quote{
		Source: types.Ref{Id: s.Id, Version: s.Version}, SellBase: sellBase, AmountIn: amountIn, Fee: zero, AmountOut: zero,
		Base: s.Base, Quote: s.Quote, Route: x.Provider + "/" + x.Pool, Height: ctx.BlockHeight(), Shadow: s.Shadow,
	}
	q.Lineage = sorted(append(slices.Clone(s.Lineage), "venue:"+q.Route))
	var faults types.Faults
	if err := k.schedule(ctx, s, &types.Observation{}, &faults); err != nil {
		return types.Quote{}, err
	}
	k.ask(ctx, *x, &q, &faults)
	q.Status, q.Reasons = faults.Result()
	return q, nil
}

func (k *Keeper) ask(ctx sdk.Context, x types.Executable, q *types.Quote, faults *types.Faults) {
	venue := k.venues[x.Provider]
	if venue == nil {
		faults.Add(types.Status_STATUS_UNAVAILABLE, types.ReasonInputMissing)
		return
	}
	// A venue that can only answer by trying has its writes dropped.
	cached, _ := ctx.CacheContext()
	v, err := venue.Quote(cached, x.Pool, q.SellBase, q.AmountIn)
	switch {
	case errors.Is(err, pledgeway.ErrInsufficient):
		faults.Add(types.Status_STATUS_INSUFFICIENT_DEPTH, types.ReasonInsufficientDepth)
		return
	case err != nil || v.Out.IsNil() || v.Fee.IsNil() || v.Marginal.IsNil() || v.Out.IsNegative() || v.Out.GT(types.MaxAmount) || v.Fee.IsNegative() || v.Fee.GT(q.AmountIn):
		faults.Add(types.Status_STATUS_UNAVAILABLE, types.ReasonInputMissing)
		return
	}
	q.Fee, q.AmountOut, q.ImpactBps, q.Simulated = v.Fee, v.Out, v.Impact(), v.Simulated
	if q.ImpactBps > x.MaxImpactBps || v.Out.IsZero() {
		faults.Add(types.Status_STATUS_INSUFFICIENT_DEPTH, types.ReasonInsufficientDepth)
	}
}

// RequireQuote implements expected.MarketData.
func (k *Keeper) RequireQuote(ctx sdk.Context, ref types.Ref, sellBase bool, amountIn sdkmath.Int) (types.Quote, error) {
	if ref.Version == 0 {
		return types.Quote{}, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "whoever moves money by a source pins its version")
	}
	params, err := k.Params.Get(ctx)
	if err != nil {
		return types.Quote{}, err
	}
	q, err := k.Quote(ctx, ref, sellBase, amountIn)
	if err != nil {
		return types.Quote{}, err
	}
	if err := types.Usable(q.Source, q.Status, q.Reasons, q.Shadow, q.Simulated, params.AllowSimulated); err != nil {
		return types.Quote{}, err
	}
	return q, nil
}

type simulatedPools struct{ k *Keeper }

func (p simulatedPools) Quote(ctx sdk.Context, pool string, sellBase bool, amountIn sdkmath.Int) (types.VenueQuote, error) {
	v, found, err := lookup(ctx, p.k.SimulatedPools, pool)
	if err != nil {
		return types.VenueQuote{}, err
	}
	if !found {
		return types.VenueQuote{}, errorsmod.Wrapf(pledgeway.ErrNotFound, "simulated pool %.80q", pool)
	}
	return v.Quote(sellBase, amountIn), nil
}

// LiquidStakingRate reads the redemption rate that x/liquidstaking commits at
// the end of a block. It has one receipt, so the subject is ignored.
type LiquidStakingRate struct {
	Query interface {
		CommittedExchangeRate(context.Context, *liquidstaking.QueryCommittedExchangeRateRequest) (*liquidstaking.QueryCommittedExchangeRateResponse, error)
	}
}

func (l LiquidStakingRate) Rate(ctx sdk.Context, _ string) (types.Rate, error) {
	res, err := l.Query.CommittedExchangeRate(ctx, &liquidstaking.QueryCommittedExchangeRateRequest{})
	if status.Code(err) == codes.NotFound {
		return types.Rate{}, errorsmod.Wrap(pledgeway.ErrNotFound, "no committed exchange rate yet")
	}
	if err != nil {
		return types.Rate{}, err
	}
	rate, err := sdkmath.LegacyNewDecFromStr(res.Rate)
	if err != nil {
		return types.Rate{}, err
	}
	return types.Rate{Value: sdkmath.NewIntFromBigInt(rate.BigInt()), Decimals: sdkmath.LegacyPrecision, Height: res.Height}, nil
}
