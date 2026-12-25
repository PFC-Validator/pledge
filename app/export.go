package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"maps"

	tmproto "github.com/cometbft/cometbft/proto/tendermint/types"

	servertypes "github.com/cosmos/cosmos-sdk/server/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	distrtypes "github.com/cosmos/cosmos-sdk/x/distribution/types"
	slashingtypes "github.com/cosmos/cosmos-sdk/x/slashing/types"
	"github.com/cosmos/cosmos-sdk/x/staking"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"

	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"

	"github.com/terra-money/core/v2/app/keepers"
	policytypes "github.com/terra-money/core/v2/x/policy/types"
	scoringtypes "github.com/terra-money/core/v2/x/scoring/types"
	vaultstypes "github.com/terra-money/core/v2/x/vaults/types"
)

// ExportAppStateAndValidators exports the state of the application for a genesis
// file.
func (app *TerraApp) ExportAppStateAndValidators(
	forZeroHeight bool,
	jailAllowedAddrs []string,
	modulesToExport []string,
) (servertypes.ExportedApp, error) {
	// as if they could withdraw from the start of the next block
	ctx := app.NewContextLegacy(true, tmproto.Header{Height: app.LastBlockHeight()})

	// We export at last height + 1, because that's the height at which
	// Tendermint will start InitChain.
	height := app.LastBlockHeight() + 1
	if forZeroHeight {
		height = 0
		app.prepForZeroHeightGenesis(ctx, jailAllowedAddrs)
	}

	genState, err := app.mm.ExportGenesis(ctx, app.appCodec)
	if err != nil {
		return servertypes.ExportedApp{}, err
	}
	if forZeroHeight && !app.hasPledgewayState(genState) {
		app.forgetWatching(genState)
	} else if forZeroHeight {
		// These records hold heights: when a signature was accepted, when a
		// delay ends. Signed documents quote some, so they cannot be moved
		// back. The new chain keeps the records by continuing the numbering.
		height = app.LastBlockHeight() + 1
	}
	appState, err := json.MarshalIndent(genState, "", "  ")
	if err != nil {
		return servertypes.ExportedApp{}, err
	}

	validators, err := staking.WriteValidators(ctx, app.Keepers.StakingKeeper)
	if err != nil {
		return servertypes.ExportedApp{}, err
	}
	return servertypes.ExportedApp{
		AppState:        appState,
		Validators:      validators,
		Height:          height,
		ConsensusParams: app.BaseApp.GetConsensusParams(ctx),
	}, nil
}

// forgetWatching drops what x/scoring has counted while nothing asked for it. It
// counts from the first block on, and the new chain starts again.
func (app *TerraApp) forgetWatching(state map[string]json.RawMessage) {
	var watch scoringtypes.GenesisState
	app.appCodec.MustUnmarshalJSON(state[scoringtypes.ModuleName], &watch)
	if len(watch.Scorecards) > 0 || len(watch.Pools.Pools) > 0 {
		return
	}
	fresh := scoringtypes.DefaultGenesis()
	fresh.Params = watch.Params
	state[scoringtypes.ModuleName] = app.appCodec.MustMarshalJSON(fresh)
}

// hasPledgewayState tells whether any of the modules of v2.24 was used. The
// namespace that x/vaults takes for itself in every genesis does not count, and
// neither does what x/scoring counts before it has a scorecard.
func (app *TerraApp) hasPledgewayState(state map[string]json.RawMessage) bool {
	unused := app.DefaultGenesis()
	state = maps.Clone(state)
	app.forgetWatching(state)
	var names, claimed policytypes.GenesisState
	app.appCodec.MustUnmarshalJSON(state[policytypes.ModuleName], &names)
	app.appCodec.MustUnmarshalJSON(unused[policytypes.ModuleName], &claimed)
	for _, n := range names.Namespaces {
		if n.Name == vaultstypes.ModuleName && n.Owner == vaultstypes.CustodyAddress().String() {
			claimed.Namespaces = append(claimed.Namespaces, n)
		}
	}
	unused[policytypes.ModuleName] = app.appCodec.MustMarshalJSON(&claimed)
	for _, name := range keepers.PledgewayModules {
		if !bytes.Equal(state[name], unused[name]) {
			return true
		}
	}
	return false
}

// prepare for fresh start at zero height
// NOTE zero height genesis is a temporary feature which will be deprecated
//
//	in favour of export at a block height
func (app *TerraApp) prepForZeroHeightGenesis(ctx context.Context, jailAllowedAddrs []string) {
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	applyAllowedAddrs := false

	// check if there is a allowed address list
	if len(jailAllowedAddrs) > 0 {
		applyAllowedAddrs = true
	}

	allowedAddrsMap := make(map[string]bool)

	for _, addr := range jailAllowedAddrs {
		_, err := sdk.ValAddressFromBech32(addr)
		if err != nil {
			log.Fatal(err)
		}
		allowedAddrsMap[addr] = true
	}

	/* Just to be safe, assert the invariants on current state. */
	app.Keepers.CrisisKeeper.AssertInvariants(sdkCtx)

	/* Handle fee distribution state. */

	// withdraw all validator commission
	app.Keepers.StakingKeeper.IterateValidators(ctx, func(_ int64, val stakingtypes.ValidatorI) (stop bool) {
		operatorAddr, err := sdk.ValAddressFromBech32(val.GetOperator())
		if err != nil {
			panic(err)
		}
		_, err = app.Keepers.DistrKeeper.WithdrawValidatorCommission(ctx, operatorAddr)
		if err != nil && !errors.Is(err, distrtypes.ErrNoValidatorCommission) {
			panic(err)
		}
		return false
	})

	// withdraw all delegator rewards
	dels, err := app.Keepers.StakingKeeper.GetAllDelegations(ctx)
	if err != nil {
		panic(err)
	}
	for _, delegation := range dels {
		delAddr, err := sdk.AccAddressFromBech32(delegation.GetDelegatorAddr())
		if err != nil {
			panic(err)
		}
		valAddr, err := sdk.ValAddressFromBech32(delegation.GetValidatorAddr())
		if err != nil {
			panic(err)
		}
		_, err = app.Keepers.DistrKeeper.WithdrawDelegationRewards(ctx, delAddr, valAddr)
		if err != nil {
			panic(err)
		}
	}

	// clear validator slash events
	app.Keepers.DistrKeeper.DeleteAllValidatorSlashEvents(ctx)

	// clear validator historical rewards
	app.Keepers.DistrKeeper.DeleteAllValidatorHistoricalRewards(ctx)

	// set context height to zero
	height := sdkCtx.BlockHeight()
	sdkCtx = sdkCtx.WithBlockHeight(0)

	// reinitialize all validators
	app.Keepers.StakingKeeper.IterateValidators(ctx, func(_ int64, val stakingtypes.ValidatorI) (stop bool) {
		// donate any unwithdrawn outstanding reward fraction tokens to the community pool
		valAddr, err := sdk.ValAddressFromBech32(val.GetOperator())
		if err != nil {
			panic(err)
		}
		scraps, err := app.Keepers.DistrKeeper.GetValidatorOutstandingRewardsCoins(ctx, valAddr)
		if err != nil {
			panic(err)
		}
		feePool, err := app.Keepers.DistrKeeper.FeePool.Get(ctx)
		if err != nil {
			panic(err)
		}
		feePool.CommunityPool = feePool.CommunityPool.Add(scraps...)
		app.Keepers.DistrKeeper.FeePool.Set(ctx, feePool)

		err = app.Keepers.DistrKeeper.Hooks().AfterValidatorCreated(ctx, valAddr)
		if err != nil {
			panic(err)
		}
		return false
	})

	// reinitialize all delegations
	for _, del := range dels {
		delAddr, err := sdk.AccAddressFromBech32(del.GetDelegatorAddr())
		if err != nil {
			panic(err)
		}
		valAddr, err := sdk.ValAddressFromBech32(del.GetValidatorAddr())
		if err != nil {
			panic(err)
		}
		err = app.Keepers.DistrKeeper.Hooks().BeforeDelegationCreated(ctx, delAddr, valAddr)
		if err != nil {
			panic(err)
		}
		err = app.Keepers.DistrKeeper.Hooks().AfterDelegationModified(ctx, delAddr, valAddr)
		if err != nil {
			panic(err)
		}
	}

	// reset context height
	sdkCtx = sdkCtx.WithBlockHeight(height)

	/* Handle staking state. */

	// iterate through redelegations, reset creation height
	app.Keepers.StakingKeeper.IterateRedelegations(ctx, func(_ int64, red stakingtypes.Redelegation) (stop bool) {
		for i := range red.Entries {
			red.Entries[i].CreationHeight = 0
		}
		app.Keepers.StakingKeeper.SetRedelegation(ctx, red)
		return false
	})

	// iterate through unbonding delegations, reset creation height
	app.Keepers.StakingKeeper.IterateUnbondingDelegations(ctx, func(_ int64, ubd stakingtypes.UnbondingDelegation) (stop bool) {
		for i := range ubd.Entries {
			ubd.Entries[i].CreationHeight = 0
		}
		app.Keepers.StakingKeeper.SetUnbondingDelegation(ctx, ubd)
		return false
	})

	// Iterate through validators by power descending, reset bond heights, and
	// update bond intra-tx counters.
	store := sdkCtx.KVStore(app.keys[stakingtypes.StoreKey])
	iter := storetypes.KVStoreReversePrefixIterator(store, stakingtypes.ValidatorsKey)
	counter := int16(0)

	for ; iter.Valid(); iter.Next() {
		addr := sdk.ValAddress(stakingtypes.AddressFromValidatorsKey(iter.Key()))
		validator, err := app.Keepers.StakingKeeper.GetValidator(ctx, addr)
		if err != nil {
			panic(err)
		}

		validator.UnbondingHeight = 0
		if applyAllowedAddrs && !allowedAddrsMap[addr.String()] {
			validator.Jailed = true
		}

		app.Keepers.StakingKeeper.SetValidator(ctx, validator)
		counter++
	}

	err = iter.Close()
	if err != nil {
		panic(err)
	}

	if _, err := app.Keepers.StakingKeeper.ApplyAndReturnValidatorSetUpdates(ctx); err != nil {
		panic(err)
	}

	/* Handle slashing state. */

	// reset start height on signing infos
	app.Keepers.SlashingKeeper.IterateValidatorSigningInfos(
		ctx,
		func(addr sdk.ConsAddress, info slashingtypes.ValidatorSigningInfo) (stop bool) {
			info.StartHeight = 0
			app.Keepers.SlashingKeeper.SetValidatorSigningInfo(ctx, addr, info)
			return false
		},
	)
}
