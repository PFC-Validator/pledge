package keeper

import (
	"errors"

	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/listoracle/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	policy "github.com/terra-money/core/v2/x/policy/types"
)

// WalletFeeds lets x/policy look wallets of this chain up in the sources. A
// policy feed ID is a source ID. fallback answers for the feeds that are not
// sources, and may be nil.
func (k *Keeper) WalletFeeds(fallback policy.WalletFeeds) policy.WalletFeeds {
	return walletFeeds{k, fallback}
}

type walletFeeds struct {
	k        *Keeper
	fallback policy.WalletFeeds
}

// Lookup returns the strictest verdict of the records that list the wallet.
// Fresh is true only when no match really means that the wallet is not listed.
func (w walletFeeds) Lookup(ctx sdk.Context, feed, wallet string) (policy.Finding, error) {
	source, err := w.k.source(ctx, feed)
	if errors.Is(err, pledgeway.ErrNotFound) && w.fallback != nil {
		return w.fallback.Lookup(ctx, feed, wallet)
	}
	if err != nil {
		return policy.Finding{}, err
	}
	address, err := pledgeway.Address("wallet", wallet)
	if err != nil {
		return policy.Finding{}, err
	}
	params, err := w.k.Params.Get(ctx)
	if err != nil {
		return policy.Finding{}, err
	}
	matches, err := w.k.matches(ctx, source.Id, params.LocalNetwork, address, ctx.BlockHeight())
	if err != nil {
		return policy.Finding{}, err
	}
	var finding policy.Finding
	for _, m := range matches {
		if finding.Verdict != policy.Verdict_VERDICT_BLOCK {
			finding.Verdict = source.VerdictOf(m.Category)
		}
	}
	coverage, err := w.k.coverage(ctx, source, params.LocalNetwork, ctx.BlockHeight())
	finding.Fresh = coverage == types.Coverage_COVERAGE_COMPLETE && !source.Shadow
	return finding, err
}
