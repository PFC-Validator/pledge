package keeper

import (
	"context"
	"errors"
	"math"
	"slices"
	"strconv"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	liquidity "github.com/terra-money/core/v2/x/liquidity/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/scoring/types"
)

type msgServer struct{ k *Keeper }

// NewMsgServerImpl returns the message service.
func NewMsgServerImpl(k *Keeper) types.MsgServer { return msgServer{k: k} }

func invalid(format string, args ...any) error {
	return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, format, args...)
}

func (s msgServer) authorize(signer string) error {
	if signer != s.k.authority {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "only %s can change the rules of scoring", s.k.authority)
	}
	return nil
}

// delegated returns a scorecard to governance or to its steward.
func (s msgServer) delegated(ctx sdk.Context, signer, id string) (types.Scorecard, bool, error) {
	c, err := s.k.GetScorecard(ctx, id)
	if err != nil {
		return c, false, err
	}
	governance := signer == s.k.authority
	if !governance && (signer == "" || signer != c.StewardAt(ctx.BlockHeight())) {
		return c, false, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "only governance and the steward of %s can do this", id)
	}
	return c, governance, nil
}

func (s msgServer) SetScorecard(goCtx context.Context, msg *types.MsgSetScorecard) (*types.MsgSetScorecardResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	if err := s.authorize(msg.Authority); err != nil {
		return nil, err
	}
	params, err := s.k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	c := msg.Scorecard
	if c.Revision != 0 || c.NextWeights != nil {
		return nil, invalid("the revision and the waiting weights are assigned")
	}
	if err := c.Validate(params); err != nil {
		return nil, err
	}
	if c.Steward != "" && c.StewardUntilHeight <= ctx.BlockHeight() {
		return nil, invalid("the steward's authority would be over already")
	}
	old, err := s.k.GetScorecard(ctx, c.Id)
	switch {
	case err == nil && old.Kind != c.Kind:
		return nil, errorsmod.Wrapf(pledgeway.ErrConflict, "scorecard %s is of %s", c.Id, old.Kind)
	case errors.Is(err, pledgeway.ErrNotFound):
		// Whoever still uses the scores of a scorecard that was removed must
		// not get something else under its name.
		if last, err := s.k.lastPublication(ctx, c.Id, math.MaxInt64); err != nil {
			return nil, err
		} else if last.Period > 0 && last.Kind != c.Kind {
			return nil, errorsmod.Wrapf(pledgeway.ErrConflict, "the last scorecard %s was of %s", c.Id, last.Kind)
		}
		cards, err := s.k.scorecards(ctx)
		if err != nil {
			return nil, err
		}
		if len(cards) >= int(params.MaxScorecards) {
			return nil, errorsmod.Wrapf(pledgeway.ErrLimit, "there are %d scorecards already", len(cards))
		}
	case err != nil:
		return nil, err
	}
	c.Revision = old.Revision + 1
	if err := s.k.Scorecards.Set(ctx, c.Id, c); err != nil {
		return nil, err
	}
	emit(ctx, types.EventScorecardSet, c.Id, "revision", number(c.Revision), "steward", c.Steward,
		"steward_until", strconv.FormatInt(c.StewardUntilHeight, 10))
	return &types.MsgSetScorecardResponse{Revision: c.Revision}, nil
}

// RemoveScorecard ends a scorecard. Those who follow it do what they do without
// scores. What it published stays as long as other publications, for work that
// is late, and an empty publication after it says that it is over.
func (s msgServer) RemoveScorecard(goCtx context.Context, msg *types.MsgRemoveScorecard) (*types.MsgRemoveScorecardResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	if err := s.authorize(msg.Authority); err != nil {
		return nil, err
	}
	c, err := s.k.GetScorecard(ctx, msg.Scorecard)
	if err != nil {
		return nil, err
	}
	state, err := s.k.State.Get(ctx)
	if err != nil {
		return nil, err
	}
	g, err := s.k.AllianceGauge.Get(ctx)
	if err != nil {
		return nil, err
	}
	if g.Scorecard == msg.Scorecard {
		return nil, errorsmod.Wrapf(pledgeway.ErrState, "the alliance gauge uses scorecard %s", msg.Scorecard)
	}
	if err := errors.Join(
		s.k.Scorecards.Remove(ctx, msg.Scorecard),
		s.k.Ratings.Clear(ctx, collections.NewPrefixedPairRange[string, string](msg.Scorecard)),
		s.k.Publications.Set(ctx, collections.Join(c.Id, state.Period), types.Publication{
			Scorecard: c.Id, Period: state.Period, Height: ctx.BlockHeight(), Kind: c.Kind, Revision: c.Revision,
		}),
	); err != nil {
		return nil, err
	}
	emit(ctx, types.EventScorecardGone, msg.Scorecard)
	return &types.MsgRemoveScorecardResponse{}, nil
}

func (s msgServer) SetWeights(goCtx context.Context, msg *types.MsgSetWeights) (*types.MsgSetWeightsResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	c, governance, err := s.delegated(ctx, msg.Signer, msg.Scorecard)
	if err != nil {
		return nil, err
	}
	if err := c.CheckWeights(msg.Weights); err != nil {
		return nil, err
	}
	effective := ctx.BlockHeight()
	if governance || c.NoticeBlocks == 0 {
		c = c.WithWeights(msg.Weights)
		c.NextWeights, c.Revision = nil, c.Revision+1
	} else {
		effective += int64(c.NoticeBlocks)
		c.NextWeights = &types.PendingWeights{Weights: msg.Weights, EffectiveHeight: effective}
	}
	if err := s.k.Scorecards.Set(ctx, c.Id, c); err != nil {
		return nil, err
	}
	emit(ctx, types.EventWeightsSet, c.Id, "signer", msg.Signer, "effective_height", strconv.FormatInt(effective, 10))
	return &types.MsgSetWeightsResponse{EffectiveHeight: effective}, nil
}

func (s msgServer) Rate(goCtx context.Context, msg *types.MsgRate) (*types.MsgRateResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	c, governance, err := s.delegated(ctx, msg.Signer, msg.Scorecard)
	if err != nil {
		return nil, err
	}
	if !c.Has(types.Metric_METRIC_RATING) {
		return nil, errorsmod.Wrapf(pledgeway.ErrState, "scorecard %s does not use ratings", c.Id)
	}
	params, err := s.k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	key := collections.Join(c.Id, msg.Subject)
	old, err := s.k.Ratings.Get(ctx, key)
	known := err == nil && ctx.BlockHeight() < old.ExpiresHeight
	if err != nil && !errors.Is(err, collections.ErrNotFound) {
		return nil, err
	}
	if known && old.ByGovernance && !governance {
		return nil, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "governance rated %s until height %d", msg.Subject, old.ExpiresHeight)
	}
	if msg.Rating == 0 {
		if !known {
			return nil, errorsmod.Wrapf(pledgeway.ErrNotFound, "rating of %.80q", msg.Subject)
		}
		emit(ctx, types.EventRated, c.Id, "subject", msg.Subject, "rating", "0", "signer", msg.Signer)
		return &types.MsgRateResponse{ExpiresHeight: ctx.BlockHeight()}, s.k.Ratings.Remove(ctx, key)
	}
	if err := s.subject(ctx, c.Kind, msg.Subject); err != nil {
		return nil, err
	}
	if msg.Blocks == 0 || msg.Blocks > params.MaxRatingBlocks {
		return nil, invalid("a rating lasts 1 to %d blocks", params.MaxRatingBlocks)
	}
	r := types.Rating{
		Scorecard: c.Id, Subject: msg.Subject, Rating: msg.Rating, Evidence: msg.Evidence, Rater: msg.Signer,
		ByGovernance: governance, Height: ctx.BlockHeight(), ExpiresHeight: ctx.BlockHeight() + int64(msg.Blocks),
	}
	if err := r.Validate(); err != nil {
		return nil, err
	}
	if err := s.k.Ratings.Set(ctx, key, r); err != nil {
		return nil, err
	}
	emit(ctx, types.EventRated, c.Id, "subject", r.Subject, "rating", number(uint64(r.Rating)), "signer", r.Rater,
		"expires_height", strconv.FormatInt(r.ExpiresHeight, 10))
	return &types.MsgRateResponse{ExpiresHeight: r.ExpiresHeight}, nil
}

// subject refuses one that the chain does not watch.
func (s msgServer) subject(ctx sdk.Context, kind types.Kind, id string) error {
	watched, err := s.k.Validators.Has(ctx, id)
	if kind == types.Kind_KIND_POOLS {
		watched, err = s.k.PoolRecords.Has(ctx, id)
	}
	if err == nil && !watched {
		err = errorsmod.Wrapf(pledgeway.ErrNotFound, "the chain does not watch %.80q", id)
	}
	return err
}

func (s msgServer) SetPools(goCtx context.Context, msg *types.MsgSetPools) (*types.MsgSetPoolsResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	if err := s.authorize(msg.Authority); err != nil {
		return nil, err
	}
	params, err := s.k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	if err := msg.Pools.Validate(params); err != nil {
		return nil, err
	}
	state, err := s.k.State.Get(ctx)
	if err != nil {
		return nil, err
	}
	old, err := s.k.PoolSet.Get(ctx)
	if err != nil {
		return nil, err
	}
	// Values that were counted at other prices do not add up with new ones.
	same := old.Unit == msg.Pools.Unit && old.UnitExponent == msg.Pools.UnitExponent &&
		!slices.ContainsFunc(old.Assets, func(a liquidity.Asset) bool {
			return slices.ContainsFunc(msg.Pools.Assets, func(b liquidity.Asset) bool { return a.Denom == b.Denom && a != b })
		})
	fewer := slices.ContainsFunc(old.Assets, func(a liquidity.Asset) bool { return !slices.Contains(msg.Pools.Assets, a) })
	kept := map[string]bool{}
	for _, p := range msg.Pools.Pools {
		if same && slices.Contains(old.Pools, p) {
			kept[p.Id] = true
			if !fewer {
				continue
			}
		}
		if err := limited(ctx, params.SampleGas, func(ctx sdk.Context) error {
			_, _, err := s.k.read(ctx, msg.Pools, p)
			return err
		}); err != nil {
			return nil, errorsmod.Wrapf(err, "pool %s", p.Id)
		}
	}
	for _, p := range msg.Pools.Pools {
		if kept[p.Id] {
			continue
		}
		if err := s.k.PoolRecords.Set(ctx, p.Id, types.NewPoolRecord(p.Id, state.Period)); err != nil {
			return nil, err
		}
	}
	for _, p := range old.Pools {
		if kept[p.Id] {
			continue
		}
		if !slices.ContainsFunc(msg.Pools.Pools, func(n types.Pool) bool { return n.Id == p.Id }) {
			if err := s.k.PoolRecords.Remove(ctx, p.Id); err != nil {
				return nil, err
			}
		}
		if !slices.Contains(msg.Pools.Pools, p) {
			// Another pool of the same name has not earned its rating.
			if err := s.forgetRatings(ctx, p.Id); err != nil {
				return nil, err
			}
		}
	}
	emit(ctx, types.EventPoolsSet, types.ModuleName, "pools", strconv.Itoa(len(msg.Pools.Pools)), "kept", strconv.Itoa(len(kept)))
	return &types.MsgSetPoolsResponse{}, s.k.PoolSet.Set(ctx, msg.Pools)
}

func (s msgServer) forgetRatings(ctx sdk.Context, pool string) error {
	cards, err := s.k.scorecards(ctx)
	if err != nil {
		return err
	}
	for _, c := range cards {
		if err := s.k.Ratings.Remove(ctx, collections.Join(c.Id, pool)); err != nil {
			return err
		}
	}
	return nil
}

func (s msgServer) SetAllianceGauge(goCtx context.Context, msg *types.MsgSetAllianceGauge) (*types.MsgSetAllianceGaugeResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	if err := s.authorize(msg.Authority); err != nil {
		return nil, err
	}
	g := msg.Gauge
	if g.ChangedPeriod != 0 {
		return nil, invalid("changed_period is assigned")
	}
	if err := g.Validate(); err != nil {
		return nil, err
	}
	old, err := s.k.AllianceGauge.Get(ctx)
	if err != nil {
		return nil, err
	}
	g.ChangedPeriod = old.ChangedPeriod
	if g.Scorecard == "" {
		g.TotalWeight = sdkmath.LegacyZeroDec()
		return &types.MsgSetAllianceGaugeResponse{}, s.k.AllianceGauge.Set(ctx, g)
	}
	if err := s.k.CheckScorecard(ctx, g.Scorecard, types.Kind_KIND_POOLS); err != nil {
		return nil, err
	}
	set, err := s.k.PoolSet.Get(ctx)
	if err != nil {
		return nil, err
	}
	least := sdkmath.LegacyZeroDec()
	for _, denom := range g.Denoms {
		if !slices.ContainsFunc(set.Pools, func(p types.Pool) bool { return p.LpDenom == denom }) {
			return nil, errorsmod.Wrapf(pledgeway.ErrNotFound, "a watched pool with the LP denom %s", denom)
		}
		asset, ok := s.k.Alliance.GetAssetByDenom(ctx, denom)
		if !ok {
			return nil, errorsmod.Wrapf(pledgeway.ErrNotFound, "alliance asset %s", denom)
		}
		if asset.RewardChangeInterval != 0 && !asset.RewardChangeRate.Equal(sdkmath.LegacyOneDec()) {
			return nil, errorsmod.Wrapf(pledgeway.ErrConflict, "the reward weight of %s already changes by itself", denom)
		}
		least = least.Add(asset.RewardWeightRange.Min)
	}
	if least.GT(g.TotalWeight) {
		return nil, invalid("the ranges of the assets need a total weight of at least %s", least)
	}
	return &types.MsgSetAllianceGaugeResponse{}, s.k.AllianceGauge.Set(ctx, g)
}

func (s msgServer) UpdateParams(goCtx context.Context, msg *types.MsgUpdateParams) (*types.MsgUpdateParamsResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	if err := s.authorize(msg.Authority); err != nil {
		return nil, err
	}
	if err := msg.Params.Validate(); err != nil {
		return nil, err
	}
	cards, err := s.k.scorecards(ctx)
	if err != nil {
		return nil, err
	}
	if len(cards) > int(msg.Params.MaxScorecards) {
		return nil, errorsmod.Wrapf(pledgeway.ErrLimit, "there are %d scorecards", len(cards))
	}
	for _, c := range cards {
		if err := c.Validate(msg.Params); err != nil {
			return nil, err
		}
	}
	set, err := s.k.PoolSet.Get(ctx)
	if err != nil {
		return nil, err
	}
	if err := set.Validate(msg.Params); err != nil {
		return nil, err
	}
	// Shorter periods begin with the one that is open.
	state, err := s.k.State.Get(ctx)
	if err != nil {
		return nil, err
	}
	state.NextHeight = min(state.NextHeight, ctx.BlockHeight()+int64(msg.Params.PeriodBlocks))
	if err := s.k.State.Set(ctx, state); err != nil {
		return nil, err
	}
	return &types.MsgUpdateParamsResponse{}, s.k.Params.Set(ctx, msg.Params)
}
