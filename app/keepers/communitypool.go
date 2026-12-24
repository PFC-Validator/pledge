package keepers

import (
	"context"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	distrkeeper "github.com/cosmos/cosmos-sdk/x/distribution/keeper"
	distrtypes "github.com/cosmos/cosmos-sdk/x/distribution/types"

	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

// communityPool is the pool of x/distribution for the modules of v2.24. A
// payment to it goes through their bank keeper, so that it runs the send hooks
// like every other payment of theirs.
type communityPool struct {
	*distrkeeper.Keeper
	bank expected.Bank
}

// Balance reads the pool's ledger and not the account that backs it.
func (p communityPool) Balance(ctx context.Context, denom string) (sdkmath.LegacyDec, error) {
	pool, err := p.FeePool.Get(ctx)
	return pool.CommunityPool.AmountOf(denom), err
}

// FundCommunityPool pays the account and then credits the ledger, as
// x/distribution does.
func (p communityPool) FundCommunityPool(ctx context.Context, amount sdk.Coins, sender sdk.AccAddress) error {
	if err := p.bank.SendCoinsFromAccountToModule(ctx, sender, distrtypes.ModuleName, amount); err != nil {
		return err
	}
	pool, err := p.FeePool.Get(ctx)
	if err != nil {
		return err
	}
	pool.CommunityPool = pool.CommunityPool.Add(sdk.NewDecCoinsFromCoins(amount...)...)
	return p.FeePool.Set(ctx, pool)
}
