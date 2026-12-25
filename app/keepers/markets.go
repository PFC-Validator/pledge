package keepers

import (
	"context"
	"errors"
	"strconv"

	errorsmod "cosmossdk.io/errors"
	"github.com/cosmos/cosmos-sdk/codec"
	"github.com/cosmos/cosmos-sdk/runtime"
	sdk "github.com/cosmos/cosmos-sdk/types"
	govv1 "github.com/cosmos/cosmos-sdk/x/gov/types/v1"

	custombankkeeper "github.com/terra-money/core/v2/x/bank/keeper"

	alliancelpkeeper "github.com/terra-money/core/v2/x/alliancelp/keeper"
	alliancelptypes "github.com/terra-money/core/v2/x/alliancelp/types"
	incentiveskeeper "github.com/terra-money/core/v2/x/incentives/keeper"
	incentivestypes "github.com/terra-money/core/v2/x/incentives/types"
	jobstypes "github.com/terra-money/core/v2/x/jobs/types"
	liquidationqueuekeeper "github.com/terra-money/core/v2/x/liquidationqueue/keeper"
	liquidationqueuetypes "github.com/terra-money/core/v2/x/liquidationqueue/types"
	liquiditykeeper "github.com/terra-money/core/v2/x/liquidity/keeper"
	liquiditytypes "github.com/terra-money/core/v2/x/liquidity/types"
	marketriskkeeper "github.com/terra-money/core/v2/x/marketrisk/keeper"
	marketrisktypes "github.com/terra-money/core/v2/x/marketrisk/types"
	operationalrisktypes "github.com/terra-money/core/v2/x/operationalrisk/types"
	perpetualskeeper "github.com/terra-money/core/v2/x/perpetuals/keeper"
	perpetualstypes "github.com/terra-money/core/v2/x/perpetuals/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	poolguardkeeper "github.com/terra-money/core/v2/x/poolguard/keeper"
	poolguardtypes "github.com/terra-money/core/v2/x/poolguard/types"
	scoringkeeper "github.com/terra-money/core/v2/x/scoring/keeper"
)

// HandlerLiquidityTick is the x/jobs handler that works through one epoch of a
// liquidity mandate. A job's payload is the mandate's ID.
const HandlerLiquidityTick = "liquidity.tick"

// setMarketKeepers builds the modules for loans, pools, perpetual markets and
// treasury liquidity. None has a market, pool or program to begin with.
func (keepers *TerraAppKeepers) setMarketKeepers(cdc codec.Codec, bank *custombankkeeper.Keeper, pool expected.CommunityPool, paying expected.Policy, chainID, authority string) {
	risk := keepers.OperationalRiskKeeper
	keepers.LiquidationQueueKeeper = liquidationqueuekeeper.NewKeeper(
		cdc, runtime.NewKVStoreService(keepers.keys[liquidationqueuetypes.StoreKey]), bank, keepers.PolicyKeeper, authority)
	keepers.MarketRiskKeeper = marketriskkeeper.NewKeeper(
		cdc, runtime.NewKVStoreService(keepers.keys[marketrisktypes.StoreKey]), bank, keepers.PolicyKeeper,
		risk.For(marketrisktypes.ModuleName, 1), keepers.MarketDataKeeper,
		keepers.LiquidationQueueKeeper.For(marketrisktypes.ModuleName), authority)
	keepers.PoolGuardKeeper = poolguardkeeper.NewKeeper(
		cdc, runtime.NewKVStoreService(keepers.keys[poolguardtypes.StoreKey]), bank, keepers.PolicyKeeper,
		risk.For(poolguardtypes.ModuleName, 1), keepers.MarketDataKeeper, authority)
	keepers.PerpetualsKeeper = perpetualskeeper.NewKeeper(
		cdc, runtime.NewKVStoreService(keepers.keys[perpetualstypes.StoreKey]), bank, keepers.IntentsKeeper, paying,
		risk.For(perpetualstypes.ModuleName, 1), keepers.MarketDataKeeper, keepers.FeesKeeper.TradeFees(), authority)

	keepers.AllianceLPKeeper = alliancelpkeeper.NewKeeper(
		cdc, runtime.NewKVStoreService(keepers.keys[alliancelptypes.StoreKey]), bank, pool, paying,
		risk.For(alliancelptypes.ModuleName, 1), authority)
	keepers.IncentivesKeeper = incentiveskeeper.NewKeeper(
		cdc, runtime.NewKVStoreService(keepers.keys[incentivestypes.StoreKey]), bank, pool, paying,
		keepers.AllianceLPKeeper, keepers.ScoringKeeper, authority)
	keepers.AllianceLPKeeper.SetIncentives(keepers.IncentivesKeeper)
	if isTestChain(chainID) {
		keepers.AllianceLPKeeper.EnableSimulatedVenue(bank)
	}
	keepers.LiquidityKeeper = liquiditykeeper.NewKeeper(
		cdc, runtime.NewKVStoreService(keepers.keys[liquiditytypes.StoreKey]), keepers.AllianceLPKeeper, paying,
		keepers.PriceOracleKeeper, keepers.ScoringKeeper, authority)
	keepers.ScoringKeeper.SetSources(scoringkeeper.Sources{
		Proposal: func(ctx context.Context, id uint64) (govv1.Proposal, error) {
			return keepers.GovKeeper.Proposals.Get(ctx, id)
		},
		Prices:   keepers.PriceOracleKeeper,
		Pools:    scoringkeeper.Pools{Book: keepers.AllianceLPKeeper, Contracts: &keepers.WasmKeeper},
		Alliance: &keepers.AllianceKeeper,
	})
	keepers.JobsKeeper.RegisterHandler(HandlerLiquidityTick, liquidityJob{keepers.LiquidityKeeper})

	risk.RegisterSubjects(operationalrisktypes.TypeMarket, anySubjects{keepers.MarketRiskKeeper, keepers.PerpetualsKeeper})
	risk.RegisterSubjects(operationalrisktypes.TypePool, anySubjects{keepers.PoolGuardKeeper, venueSubjects{keepers}})
}

// anySubjects asks several modules whose objects share a scope type. The first
// one that knows the object names its owner.
type anySubjects []operationalrisktypes.Subjects

func (s anySubjects) SubjectOwner(ctx sdk.Context, ref string) (sdk.AccAddress, error) {
	for _, k := range s {
		if owner, err := k.SubjectOwner(ctx, ref); !errors.Is(err, pledgeway.ErrNotFound) {
			return owner, err
		}
	}
	return nil, errorsmod.Wrapf(pledgeway.ErrNotFound, "%.80q", ref)
}

// venueSubjects answers for the pools of the LP book. Governance registers
// those and they have no owner, so the owner of their namespace is it.
type venueSubjects struct{ keepers *TerraAppKeepers }

func (v venueSubjects) SubjectOwner(ctx sdk.Context, ref string) (sdk.AccAddress, error) {
	venue, err := v.keepers.AllianceLPKeeper.GetVenue(ctx, ref)
	if err != nil {
		return nil, err
	}
	return v.keepers.PolicyKeeper.NamespaceOwner(ctx, pledgeway.Namespace(venue.Id))
}

// liquidityJob lets a job pay for the ticks of a mandate. Anyone may tick, so
// a job may name any mandate, and it decides nothing about the funds.
type liquidityJob struct{ liquidity *liquiditykeeper.Keeper }

var _ expected.JobHandler = liquidityJob{}

func (h liquidityJob) Validate(ctx sdk.Context, job jobstypes.Job) error {
	_, err := h.liquidity.GetMandate(ctx, string(job.Terms.Payload))
	return err
}

// Run does one step, because a mandate takes one in a block. The cursor is the
// mandate's epoch, and the job's epoch is done when that one is closed.
func (h liquidityJob) Run(ctx sdk.Context, req expected.JobRequest) (expected.JobProgress, error) {
	mandate := string(req.Job.Terms.Payload)
	if len(req.Cursor) > 0 {
		m, err := h.liquidity.GetMandate(ctx, mandate)
		if err != nil {
			return expected.JobProgress{}, err
		}
		// Someone else sent the last steps.
		if string(req.Cursor) != strconv.FormatUint(m.Epoch.Number, 10) || m.Epoch.Phase == liquiditytypes.Phase_PHASE_CLOSED {
			return expected.JobProgress{Work: 1, Done: true}, nil
		}
	}
	epoch, err := h.liquidity.Tick(ctx, &liquiditytypes.MsgTick{Signer: req.Keeper, Mandate: mandate})
	if err != nil {
		return expected.JobProgress{}, err
	}
	if epoch.Phase == liquiditytypes.Phase_PHASE_CLOSED {
		return expected.JobProgress{Work: 1, Done: true}, nil
	}
	return expected.JobProgress{Work: 1, Cursor: []byte(strconv.FormatUint(epoch.Number, 10))}, nil
}

// Missed does nothing: a mandate without ticks keeps its positions.
func (h liquidityJob) Missed(sdk.Context, expected.JobRequest) ([]pledgeway.EffectRef, error) {
	return nil, nil
}

// CanRelease agrees, because no reservation belongs to the handler.
func (h liquidityJob) CanRelease(sdk.Context, jobstypes.Job, string) error { return nil }
