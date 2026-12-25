package keeper

import (
	"fmt"
	"slices"
	"sort"

	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/liquidstaking/types"
	scoringtypes "github.com/terra-money/core/v2/x/scoring/types"
)

// SchedulePolicyRevision stores a weight table that takes effect at the
// boundary opening its first epoch. A revision is never retroactive and its
// version must be newer than every stored one. It replaces every scheduled
// revision that names the same epoch or a later one: once the new revision
// is active an older version can never take effect, so it is not kept.
func (k *Keeper) SchedulePolicyRevision(ctx sdk.Context, revision types.PolicyRevision) error {
	if err := revision.Validate(); err != nil {
		return err
	}
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	if uint32(len(revision.Weights)) > params.MaxTrackedValidators {
		return types.ErrInvalidRevision.Wrapf("%d validators exceed the limit of %d", len(revision.Weights), params.MaxTrackedValidators)
	}
	if revision.Scorecard != "" {
		if limit := scoredLimit(params); revision.MaxScoredValidators > limit {
			return types.ErrInvalidRevision.Wrapf("%d scored validators exceed the limit of %d", revision.MaxScoredValidators, limit)
		}
		if uint32(len(revision.Excluded)) > maxExcluded {
			return types.ErrInvalidRevision.Wrapf("more than %d validators are excluded", maxExcluded)
		}
		// A roster can be edited when its scorecard is gone. The last table is
		// in use then.
		newest, _, err := k.newestRevision(ctx)
		if err != nil {
			return err
		}
		if newest.Scorecard != revision.Scorecard {
			if k.scores == nil {
				return types.ErrInvalidRevision.Wrap("this chain has no scores")
			}
			if err := k.scores.CheckScorecard(ctx, revision.Scorecard, scoringtypes.Kind_KIND_VALIDATORS); err != nil {
				return err
			}
		}
	}
	epoch, err := k.Epoch.Get(ctx)
	if err != nil {
		return err
	}
	if revision.FirstEpoch <= epoch.Number {
		return types.ErrInvalidRevision.Wrapf("first epoch %d is not after the current epoch %d", revision.FirstEpoch, epoch.Number)
	}
	latest := epoch.ActiveRevision
	var replaced []uint64
	if err := k.Revisions.Walk(ctx, nil, func(version uint64, r types.PolicyRevision) (bool, error) {
		if version > latest {
			latest = version
		}
		if version != epoch.ActiveRevision && r.FirstEpoch >= revision.FirstEpoch {
			replaced = append(replaced, version)
		}
		return false, nil
	}); err != nil {
		return err
	}
	if revision.Version <= latest {
		return types.ErrInvalidRevision.Wrapf("version %d is not newer than %d", revision.Version, latest)
	}
	// Nothing is stored or removed unless the revision is accepted.
	cache, commit := ctx.CacheContext()
	for _, version := range replaced {
		if err := k.Revisions.Remove(cache, version); err != nil {
			return err
		}
	}
	// The limit is on every validator the module has to follow, not only
	// on those one table names. A revision that names no new validator is
	// accepted even over the limit, so a roster can always shrink.
	tracked, err := k.trackedValidators(cache, epoch)
	if err != nil {
		return err
	}
	added := 0
	for _, w := range revision.Weights {
		if !tracked[w.Validator] {
			added++
		}
	}
	if added > 0 && uint32(len(tracked)+added) > params.MaxTrackedValidators {
		return types.ErrInvalidRevision.Wrapf(
			"the module follows %d validators and the revision adds %d; the limit is %d",
			len(tracked), added, params.MaxTrackedValidators)
	}
	if err := k.Revisions.Set(cache, revision.Version, revision.Canonical()); err != nil {
		return err
	}
	commit()
	ctx.EventManager().EmitEvent(sdk.NewEvent("liquidstaking_policy_scheduled",
		sdk.NewAttribute("version", fmt.Sprint(revision.Version)),
		sdk.NewAttribute("first_epoch", fmt.Sprint(revision.FirstEpoch)),
		sdk.NewAttribute("replaced", fmt.Sprint(len(replaced)))))
	return nil
}

// newestRevision is the stored revision with the highest version: the last
// roster governance decided on, whether it is active yet or not. The second
// result is false while the module has no roster.
func (k *Keeper) newestRevision(ctx sdk.Context) (types.PolicyRevision, bool, error) {
	var newest types.PolicyRevision
	found := false
	err := k.Revisions.Walk(ctx, nil, func(version uint64, r types.PolicyRevision) (bool, error) {
		if !found || version > newest.Version {
			newest, found = r, true
		}
		return false, nil
	})
	return newest, found, err
}

// scheduleRoster schedules weights as the revision that follows base, and with
// a scorecard the validators that are excluded from it. It
// takes effect at the next epoch, or at base's first epoch if that is later,
// so an edit never takes effect before the roster it edits. Everything else
// in the revision carries over.
func (k *Keeper) scheduleRoster(ctx sdk.Context, base types.PolicyRevision, weights []types.ValidatorWeight, excluded []string) (types.PolicyRevision, error) {
	epoch, err := k.Epoch.Get(ctx)
	if err != nil {
		return types.PolicyRevision{}, err
	}
	revision := base
	revision.Version = max(base.Version, epoch.ActiveRevision) + 1
	revision.FirstEpoch = max(epoch.Number+1, base.FirstEpoch)
	revision.Weights, revision.Excluded = weights, excluded
	if err := k.SchedulePolicyRevision(ctx, revision); err != nil {
		return types.PolicyRevision{}, err
	}
	return revision.Canonical(), nil
}

// AddValidators schedules the newest roster with validators added to it.
// Each must be a validator x/staking knows and must not be on that roster.
// With no roster yet, the validators are the first one. On a roster that
// follows scores, one that was removed can be chosen by its score again.
func (k *Keeper) AddValidators(ctx sdk.Context, validators []types.ValidatorWeight) (types.PolicyRevision, error) {
	if len(validators) == 0 {
		return types.PolicyRevision{}, types.ErrInvalidRevision.Wrap("no validator to add")
	}
	base, _, err := k.newestRevision(ctx)
	if err != nil {
		return types.PolicyRevision{}, err
	}
	on := make(map[string]bool, len(base.Weights)+len(validators))
	weights := append([]types.ValidatorWeight(nil), base.Weights...)
	for _, w := range base.Weights {
		on[w.Validator] = true
	}
	for _, w := range validators {
		addr, err := sdk.ValAddressFromBech32(w.Validator)
		if err != nil {
			return types.PolicyRevision{}, types.ErrInvalidRevision.Wrapf("validator %q: %s", w.Validator, err)
		}
		if on[w.Validator] {
			return types.PolicyRevision{}, types.ErrInvalidRevision.Wrapf(
				"validator %s is already on the roster; remove it and add it again to change its weight", w.Validator)
		}
		if _, err := k.staking.GetValidator(ctx, addr); err != nil {
			return types.PolicyRevision{}, types.ErrInvalidRevision.Wrapf("validator %s: %s", w.Validator, err)
		}
		on[w.Validator] = true
		weights = append(weights, w)
	}
	excluded := slices.DeleteFunc(slices.Clone(base.Excluded), func(v string) bool { return on[v] })
	return k.scheduleRoster(ctx, base, weights, excluded)
}

// RemoveValidators schedules the newest roster without the validators named.
// Each must be on it, and one validator at least must remain: with an empty
// roster no deposit could be placed. On a roster that follows scores every
// validator is, and those named get no target whatever their scores are.
func (k *Keeper) RemoveValidators(ctx sdk.Context, validators []string) (types.PolicyRevision, error) {
	if len(validators) == 0 {
		return types.PolicyRevision{}, types.ErrInvalidRevision.Wrap("no validator to remove")
	}
	base, _, err := k.newestRevision(ctx)
	if err != nil {
		return types.PolicyRevision{}, err
	}
	leaving := make(map[string]bool, len(validators))
	for _, validator := range validators {
		listed := false
		for _, w := range base.Weights {
			listed = listed || w.Validator == validator
		}
		if base.Scorecard != "" {
			addr, err := sdk.ValAddressFromBech32(validator)
			listed = err == nil && addr.String() == validator && !slices.Contains(base.Excluded, validator)
		}
		if !listed || leaving[validator] {
			return types.PolicyRevision{}, types.ErrInvalidRevision.Wrapf("validator %s is not on the roster", validator)
		}
		leaving[validator] = true
	}
	var weights []types.ValidatorWeight
	for _, w := range base.Weights {
		if !leaving[w.Validator] {
			weights = append(weights, w)
		}
	}
	excluded := slices.Clone(base.Excluded)
	if base.Scorecard != "" {
		excluded = append(excluded, validators...)
	} else if len(weights) == 0 {
		return types.PolicyRevision{}, types.ErrInvalidRevision.Wrap("the last validator cannot be removed; add another first")
	}
	return k.scheduleRoster(ctx, base, weights, excluded)
}

// SetIssuance is governance's switch for deposits. It also configures the
// roster while the module has none. Once there is a roster, targets must be
// empty or repeat it: a roster is changed by adding and removing validators.
func (k *Keeper) SetIssuance(ctx sdk.Context, issuance types.IssuanceParams) error {
	if len(issuance.Targets) > 0 {
		base, found, err := k.newestRevision(ctx)
		if err != nil {
			return err
		}
		if !found {
			if _, err := k.AddValidators(ctx, issuance.Targets); err != nil {
				return err
			}
		} else {
			same := len(base.Weights) == len(issuance.Targets)
			given := types.PolicyRevision{Weights: issuance.Targets}.Canonical().Weights
			for i := 0; same && i < len(given); i++ {
				same = given[i] == base.Weights[i]
			}
			if !same {
				return types.ErrInvalidRevision.Wrap("the roster is already configured; change it with MsgAddValidator or MsgRemoveValidator")
			}
		}
	}
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	params.DepositsDisabled = !issuance.Enabled
	if err := k.Params.Set(ctx, params); err != nil {
		return err
	}
	ctx.EventManager().EmitEvent(sdk.NewEvent("liquidstaking_deposits_switched",
		sdk.NewAttribute("enabled", fmt.Sprint(issuance.Enabled))))
	return nil
}

// trackedValidators is every validator the module has to follow: one with a
// target now or in a stored revision, a delegation, an unbonding entry of a
// batch, or a departed-stake entry that has not expired. The per-block
// check, a boundary and a slash each do work for some of them.
func (k *Keeper) trackedValidators(ctx sdk.Context, epoch types.EpochState) (map[string]bool, error) {
	tracked := make(map[string]bool)
	for _, w := range epoch.Eligible {
		tracked[w.Validator] = true
	}
	if epoch.LastScored != nil {
		for _, w := range epoch.LastScored.Weights {
			tracked[w.Validator] = true
		}
	}
	if err := k.Revisions.Walk(ctx, nil, func(_ uint64, r types.PolicyRevision) (bool, error) {
		for _, w := range r.Weights {
			tracked[w.Validator] = true
		}
		return false, nil
	}); err != nil {
		return nil, err
	}
	if err := k.Positions.Walk(ctx, nil, func(validator string, _ types.Position) (bool, error) {
		tracked[validator] = true
		return false, nil
	}); err != nil {
		return nil, err
	}
	if err := k.Entries.Walk(ctx, nil, func(_ uint64, e types.UnbondingEntry) (bool, error) {
		tracked[e.Validator] = true
		return false, nil
	}); err != nil {
		return nil, err
	}
	now := ctx.BlockTime()
	if err := k.Departed.Walk(ctx, nil, func(_ departedKey, e types.DepartedEntry) (bool, error) {
		if e.ExpiryTime.After(now) {
			tracked[e.Validator] = true
		}
		return false, nil
	}); err != nil {
		return nil, err
	}
	return tracked, nil
}

// retarget is the cutoff of the epoch being opened. It activates the newest
// revision whose first epoch has arrived, drops the revisions it supersedes
// and fixes the table of validators that are eligible for a target.
func (k *Keeper) retarget(ctx sdk.Context, number uint64) error {
	epoch, err := k.Epoch.Get(ctx)
	if err != nil {
		return err
	}
	var superseded []uint64
	if err := k.Revisions.Walk(ctx, nil, func(version uint64, r types.PolicyRevision) (bool, error) {
		if r.FirstEpoch <= number && version > epoch.ActiveRevision {
			epoch.ActiveRevision = version
		}
		return false, nil
	}); err != nil {
		return err
	}
	// Whatever is stored under a lower version than the active revision
	// can never take effect: the revisions it follows, and any that was
	// scheduled for a later epoch before it.
	if err := k.Revisions.Walk(ctx, nil, func(version uint64, _ types.PolicyRevision) (bool, error) {
		if version < epoch.ActiveRevision {
			superseded = append(superseded, version)
		}
		return false, nil
	}); err != nil {
		return err
	}
	for _, version := range superseded {
		if err := k.Revisions.Remove(ctx, version); err != nil {
			return err
		}
	}
	hadTarget := make(map[string]bool, len(epoch.Eligible))
	for _, w := range epoch.Eligible {
		hadTarget[w.Validator] = true
	}
	before, last := epoch.Eligible, epoch.LastScored
	epoch.Eligible, epoch.ScorePeriod, epoch.LastScored = nil, 0, nil
	if epoch.ActiveRevision != 0 {
		active, err := k.Revisions.Get(ctx, epoch.ActiveRevision)
		if err != nil {
			return err
		}
		b, err := k.readBacking(ctx)
		if err != nil {
			return err
		}
		g, err := k.readGates(ctx, active, b)
		if err != nil {
			return err
		}
		params, err := k.Params.Get(ctx)
		if err != nil {
			return err
		}
		// A validator without a target must rank inside the entry margin.
		// One that has a target keeps it while it ranks within the set size.
		entry := g.size - int(params.EntryMargin)
		fit := func(table []types.ValidatorWeight) (out []types.ValidatorWeight, err error) {
			for _, w := range table {
				if slices.Contains(active.Excluded, w.Validator) {
					continue
				}
				addr, err := sdk.ValAddressFromBech32(w.Validator)
				if err != nil {
					return nil, err
				}
				v, err := k.staking.GetValidator(ctx, addr)
				if err != nil {
					continue
				}
				limit := entry
				if hadTarget[w.Validator] {
					limit = g.size
				}
				if g.refuse(v, limit) == "" {
					out = append(out, w)
				}
			}
			return out, nil
		}
		if active.Scorecard == "" {
			if epoch.Eligible, err = fit(active.Weights); err != nil {
				return err
			}
			return k.Epoch.Set(ctx, epoch)
		}
		best, period, err := k.scoredTable(ctx, active, epoch, params, hadTarget, fit)
		if err != nil {
			ctx.EventManager().EmitEvent(sdk.NewEvent("liquidstaking_scores_not_used",
				sdk.NewAttribute("scorecard", active.Scorecard), sdk.NewAttribute("reason", err.Error())))
		} else if len(best) >= int(active.MinScoredValidators) {
			last = &types.ScoredTable{Scorecard: active.Scorecard, Period: period, Weights: best}
		} else {
			ctx.EventManager().EmitEvent(sdk.NewEvent("liquidstaking_scores_not_used",
				sdk.NewAttribute("scorecard", active.Scorecard), sdk.NewAttribute("reason", "too few validators are fit"),
				sdk.NewAttribute("fit", fmt.Sprint(len(best)))))
		}
		if last == nil || last.Scorecard != active.Scorecard {
			last = &types.ScoredTable{Scorecard: active.Scorecard, Weights: before}
		}
		epoch.LastScored = last
		// The first table with enough validators is used, and otherwise the one
		// with the most: a few are better than none, which would stop deposits.
		tables := []types.ScoredTable{*last, {Weights: active.Weights}, {Period: period, Weights: best}}
		if last.Period == 0 {
			tables[0], tables[1] = tables[1], tables[0]
		}
		for _, t := range tables {
			table, err := fit(t.Weights)
			if err != nil {
				return err
			}
			if t.Period > 0 {
				table = spread(table, int(active.MinScoredValidators))
			}
			if len(table) > len(epoch.Eligible) {
				epoch.Eligible, epoch.ScorePeriod = table, t.Period
			}
			if len(table) >= int(active.MinScoredValidators) {
				break
			}
		}
	}
	return k.Epoch.Set(ctx, epoch)
}

// spread lowers the largest weights until none is more than one part in least
// of all of them. With no more validators than that, all get the same.
func spread(table []types.ValidatorWeight, least int) []types.ValidatorWeight {
	least = min(least, len(table))
	sorted, rest := make([]uint64, len(table)), uint64(0)
	for i, w := range table {
		sorted[i] = w.Weight
		rest += w.Weight
	}
	slices.Sort(sorted)
	for most := len(sorted) - 1; least > 0; most, least = most-1, least-1 {
		if limit := rest / uint64(least); sorted[most] <= limit {
			for i := range table {
				table[i].Weight = min(table[i].Weight, limit)
			}
			break
		}
		rest -= sorted[most]
	}
	return table
}

// maxExcluded bounds a revision's list of excluded validators.
const maxExcluded = 100

// scoredLimit is how many validators the scores can make the module follow. A
// quarter of the places stays free, so that governance can always name others.
func scoredLimit(params types.Params) uint32 {
	return params.MaxTrackedValidators - params.MaxTrackedValidators/4
}

// incumbentMargin is how much better, in basis points, a score has to be to
// take the place of a validator that has a target. Without it two validators
// with nearly the same score could trade places, and stake, at every epoch.
const incumbentMargin = 500

// scoredTable is the table that the last published scores make: the best
// validators that are fit for a target, weighted by their scores. They can be
// fewer than the revision asks for. epoch has no targets, so that a validator
// followed only for its old one makes room.
func (k *Keeper) scoredTable(
	ctx sdk.Context, revision types.PolicyRevision, epoch types.EpochState, params types.Params, hadTarget map[string]bool,
	fit func([]types.ValidatorWeight) ([]types.ValidatorWeight, error),
) ([]types.ValidatorWeight, uint64, error) {
	if k.scores == nil {
		return nil, 0, types.ErrNoEligible.Wrap("this chain has no scores")
	}
	p, scores, err := k.scores.ScoresAt(ctx, revision.Scorecard, ctx.BlockHeight())
	if err != nil {
		return nil, 0, err
	}
	var table []types.ValidatorWeight
	for _, s := range scores {
		if s.Score > 0 {
			table = append(table, types.ValidatorWeight{Validator: s.Subject, Weight: uint64(s.Score)})
		}
	}
	if table, err = fit(table); err != nil {
		return nil, 0, err
	}
	// The scores come in the order of the addresses, which decides between
	// equal ones.
	standing := func(w types.ValidatorWeight) uint64 {
		if hadTarget[w.Validator] {
			return w.Weight + incumbentMargin
		}
		return w.Weight
	}
	sort.SliceStable(table, func(i, j int) bool { return standing(table[i]) > standing(table[j]) })
	tracked, err := k.trackedValidators(ctx, epoch)
	if err != nil {
		return nil, 0, err
	}
	var best []types.ValidatorWeight
	for _, w := range table {
		if uint32(len(best)) == revision.MaxScoredValidators {
			break
		}
		if !tracked[w.Validator] {
			if uint32(len(tracked)) >= scoredLimit(params) {
				continue
			}
			tracked[w.Validator] = true
		}
		best = append(best, w)
	}
	return types.PolicyRevision{Weights: best}.Canonical().Weights, p.Period, nil
}
