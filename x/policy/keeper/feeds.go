package keeper

import (
	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/policy/types"
)

// storedFeeds reads the lists that publishers store in this module.
type storedFeeds struct{ k *Keeper }

var _ types.WalletFeeds = storedFeeds{}

func (s storedFeeds) Lookup(ctx sdk.Context, id, wallet string) (types.Finding, error) {
	feed, err := s.k.Feeds.Get(ctx, id)
	if err != nil {
		return types.Finding{}, notFound(err, "feed %.80q", id)
	}
	entry, _, err := find(ctx, s.k.FeedEntries, collections.Join(id, wallet))
	return types.Finding{Verdict: entry.Verdict, Fresh: feed.FreshAt(ctx.BlockHeight())}, err
}
