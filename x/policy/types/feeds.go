package types

import sdk "github.com/cosmos/cosmos-sdk/types"

// Finding is what a feed says about one wallet.
type Finding struct {
	// Verdict is VERDICT_UNSPECIFIED when the feed does not list the wallet.
	Verdict Verdict
	// Fresh is false when the feed has not been refreshed in time. The verdict
	// of a stale feed still counts.
	Fresh bool
}

// WalletFeeds looks wallets up on feeds. The lists that publishers store in
// this module are the first implementation; an oracle can take their place.
type WalletFeeds interface {
	// Lookup returns pledgeway.ErrNotFound for a feed that does not exist.
	Lookup(ctx sdk.Context, feed, wallet string) (Finding, error)
}
