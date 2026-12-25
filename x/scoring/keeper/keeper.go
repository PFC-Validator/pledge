// Package keeper measures validators and liquidity pools, and publishes their
// scores under scorecards that governance wrote. It holds no funds and moves
// none. The modules that allocate funds read the scores and apply their own
// limits.
package keeper

import (
	"context"
	"errors"

	"cosmossdk.io/collections"
	corestore "cosmossdk.io/core/store"
	errorsmod "cosmossdk.io/errors"
	"cosmossdk.io/log/v2"
	"github.com/cosmos/cosmos-sdk/codec"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	govv1 "github.com/cosmos/cosmos-sdk/x/gov/types/v1"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"

	alliancetypes "github.com/terra-money/core/v2/x/alliance/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	"github.com/terra-money/core/v2/x/scoring/types"
)

// Staking is the part of x/staking that this module reads.
type Staking interface {
	GetValidator(ctx context.Context, address sdk.ValAddress) (stakingtypes.Validator, error)
	GetValidatorByConsAddr(ctx context.Context, address sdk.ConsAddress) (stakingtypes.Validator, error)
	ValidatorByHistoricalConsAddr(ctx context.Context, address sdk.ConsAddress) (stakingtypes.Validator, error)
}

// Alliance is the part of x/alliance that this module uses.
type Alliance interface {
	GetAssetByDenom(ctx context.Context, denom string) (alliancetypes.AllianceAsset, bool)
	UpdateAllianceAsset(ctx context.Context, asset alliancetypes.AllianceAsset) error
}

// Sources are what the module measures, besides x/staking.
type Sources struct {
	// Proposal returns a proposal of x/gov, or collections.ErrNotFound.
	Proposal func(ctx context.Context, id uint64) (govv1.Proposal, error)
	Prices   expected.PriceOracle
	Pools    PoolReader
	Alliance Alliance
}

type (
	pairKey     = collections.Pair[string, string]
	snapshotKey = collections.Pair[uint64, string]
	periodKey   = collections.Pair[string, uint64]
	scoreKey    = collections.Triple[string, uint64, string]
)

// Keeper owns the records and the scores.
type Keeper struct {
	authority string
	staking   Staking
	Sources

	Schema             collections.Schema
	Params             collections.Item[types.Params]
	State              collections.Item[types.State]
	Scorecards         collections.Map[string, types.Scorecard]
	Ratings            collections.Map[pairKey, types.Rating]
	PoolSet            collections.Item[types.PoolSet]
	AllianceGauge      collections.Item[types.AllianceGauge]
	Validators         collections.Map[string, types.ValidatorRecord]
	PoolRecords        collections.Map[string, types.PoolRecord]
	Periods            collections.Map[uint64, types.Period]
	ValidatorSnapshots collections.Map[snapshotKey, types.ValidatorRecord]
	PoolSnapshots      collections.Map[snapshotKey, types.PoolRecord]
	Publications       collections.Map[periodKey, types.Publication]
	Scores             collections.Map[scoreKey, types.Score]
	Ballots            collections.KeySet[snapshotKey]
}

var _ expected.Scores = (*Keeper)(nil)

// NewKeeper wires the keeper. It needs its sources before the first block.
func NewKeeper(cdc codec.BinaryCodec, store corestore.KVStoreService, staking Staking, authority string) *Keeper {
	sb := collections.NewSchemaBuilder(store)
	pairs := collections.PairKeyCodec(collections.StringKey, collections.StringKey)
	snapshots := collections.PairKeyCodec(collections.Uint64Key, collections.StringKey)
	periods := collections.PairKeyCodec(collections.StringKey, collections.Uint64Key)
	scores := collections.TripleKeyCodec(collections.StringKey, collections.Uint64Key, collections.StringKey)
	k := &Keeper{
		authority: authority, staking: staking,
		Params:             collections.NewItem(sb, types.ParamsKey, "params", codec.CollValue[types.Params](cdc)),
		State:              collections.NewItem(sb, types.StateKey, "state", codec.CollValue[types.State](cdc)),
		Scorecards:         collections.NewMap(sb, types.ScorecardsKey, "scorecards", collections.StringKey, codec.CollValue[types.Scorecard](cdc)),
		Ratings:            collections.NewMap(sb, types.RatingsKey, "ratings", pairs, codec.CollValue[types.Rating](cdc)),
		PoolSet:            collections.NewItem(sb, types.PoolsKey, "pools", codec.CollValue[types.PoolSet](cdc)),
		AllianceGauge:      collections.NewItem(sb, types.AllianceGaugeKey, "alliance_gauge", codec.CollValue[types.AllianceGauge](cdc)),
		Validators:         collections.NewMap(sb, types.ValidatorsKey, "validators", collections.StringKey, codec.CollValue[types.ValidatorRecord](cdc)),
		PoolRecords:        collections.NewMap(sb, types.PoolRecordsKey, "pool_records", collections.StringKey, codec.CollValue[types.PoolRecord](cdc)),
		Periods:            collections.NewMap(sb, types.PeriodsKey, "periods", collections.Uint64Key, codec.CollValue[types.Period](cdc)),
		ValidatorSnapshots: collections.NewMap(sb, types.ValidatorSnapshotsKey, "validator_snapshots", snapshots, codec.CollValue[types.ValidatorRecord](cdc)),
		PoolSnapshots:      collections.NewMap(sb, types.PoolSnapshotsKey, "pool_snapshots", snapshots, codec.CollValue[types.PoolRecord](cdc)),
		Publications:       collections.NewMap(sb, types.PublicationsKey, "publications", periods, codec.CollValue[types.Publication](cdc)),
		Scores:             collections.NewMap(sb, types.ScoresKey, "scores", scores, codec.CollValue[types.Score](cdc)),
		Ballots:            collections.NewKeySet(sb, types.BallotsKey, "ballots", snapshots),
	}
	schema, err := sb.Build()
	if err != nil {
		panic(err)
	}
	k.Schema = schema
	return k
}

// SetSources connects what is built after this module.
func (k *Keeper) SetSources(s Sources) { k.Sources = s }

// BeginBlocker counts the last commit, samples pools and closes the period
// when it is due. Nothing that goes wrong here can stop the chain.
func (k *Keeper) BeginBlocker(ctx sdk.Context) {
	k.contained(ctx, "observe", k.observe)
	k.sample(ctx)
	k.contained(ctx, "remember", k.remember)
	k.contained(ctx, "close", k.closePeriod)
}

// limited keeps the writes and events of do only when it succeeds, and turns
// a panic into an error. A gas limit of zero means none.
func limited(ctx sdk.Context, gas uint64, do func(sdk.Context) error) (err error) {
	cached, write := ctx.CacheContext()
	if gas > 0 {
		cached = cached.WithGasMeter(storetypes.NewGasMeter(gas))
	}
	defer func() {
		if r := recover(); r != nil {
			err = errorsmod.Wrapf(pledgeway.ErrState, "panic: %v", r)
		}
	}()
	if err := do(cached); err != nil {
		return err
	}
	write()
	return nil
}

// contained is limited for the work of a block, where an error is only noted.
func (k *Keeper) contained(ctx sdk.Context, step string, do func(sdk.Context) error) {
	if err := limited(ctx, 0, do); err != nil {
		k.log(ctx).Error("a step failed", "step", step, "error", err)
	}
}

func (k *Keeper) log(ctx sdk.Context) log.Logger {
	return ctx.Logger().With("module", "x/"+types.ModuleName)
}

func notFound(err error, kind, id string) error {
	if errors.Is(err, collections.ErrNotFound) {
		return errorsmod.Wrapf(pledgeway.ErrNotFound, "%s %.160q", kind, id)
	}
	return err
}

// GetScorecard returns a scorecard, or pledgeway.ErrNotFound. A steward's
// weights whose notice is over are in force.
func (k *Keeper) GetScorecard(ctx sdk.Context, id string) (types.Scorecard, error) {
	c, err := k.Scorecards.Get(ctx, id)
	if err != nil {
		return c, notFound(err, "scorecard", id)
	}
	if n := c.NextWeights; n != nil && ctx.BlockHeight() >= n.EffectiveHeight {
		c = c.WithWeights(n.Weights)
		c.NextWeights, c.Revision = nil, c.Revision+1
	}
	return c, nil
}

// CheckScorecard implements expected.Scores.
func (k *Keeper) CheckScorecard(ctx sdk.Context, id string, kind types.Kind) error {
	c, err := k.GetScorecard(ctx, id)
	if err == nil && c.Kind != kind {
		err = errorsmod.Wrapf(pledgeway.ErrState, "scorecard %s is of %s", id, c.Kind)
	}
	return err
}

// ScoresAt implements expected.Scores.
func (k *Keeper) ScoresAt(ctx sdk.Context, id string, height int64) (types.Publication, []types.Score, error) {
	found, err := k.lastPublication(ctx, id, height)
	switch {
	case err != nil:
		return found, nil, err
	case found.Period == 0:
		return found, nil, errorsmod.Wrapf(pledgeway.ErrNotFound, "scores of %.80q", id)
	case found.Scored == 0:
		return found, nil, errorsmod.Wrapf(pledgeway.ErrHeld, "nobody has a score on %.80q", id)
	}
	scores, err := k.scores(ctx, id, found.Period)
	return found, scores, err
}

// lastPublication is a scorecard's last one at or before a height. Its period is
// zero when there is none.
func (k *Keeper) lastPublication(ctx sdk.Context, id string, height int64) (found types.Publication, err error) {
	err = k.Publications.Walk(ctx, collections.NewPrefixedPairRange[string, uint64](id).Descending(), func(_ periodKey, p types.Publication) (bool, error) {
		if p.Height <= height {
			found = p
		}
		return found.Period > 0, nil
	})
	return found, err
}

func (k *Keeper) scores(ctx context.Context, id string, period uint64) ([]types.Score, error) {
	it, err := k.Scores.Iterate(ctx, collections.NewSuperPrefixedTripleRange[string, uint64, string](id, period))
	if err != nil {
		return nil, err
	}
	return it.Values()
}

func emit(ctx sdk.Context, event, object string, attrs ...string) {
	e := sdk.NewEvent(event,
		sdk.NewAttribute("module_version", types.ModuleVersion),
		sdk.NewAttribute("object_id", object))
	for i := 0; i+1 < len(attrs); i += 2 {
		e = e.AppendAttributes(sdk.NewAttribute(attrs[i], attrs[i+1]))
	}
	ctx.EventManager().EmitEvent(e)
}
