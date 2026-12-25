package types

import (
	"context"

	"cosmossdk.io/collections"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
)

const (
	// ModuleName is also the module account that holds reserved fees.
	ModuleName = "fees"
	// StoreKey differs, because no store name may begin another one, and
	// x/feeshare has its own.
	StoreKey = "modulefees"
)

var (
	ParamsKey       = collections.NewPrefix(1)
	SchedulesKey    = collections.NewPrefix(2)
	LastRevisionKey = collections.NewPrefix(3)
	ReceiptsKey     = collections.NewPrefix(4)
	SeriesKey       = collections.NewPrefix(5)
	ReservationsKey = collections.NewPrefix(6)
	HeldKey         = collections.NewPrefix(7)
	CalendarKey     = collections.NewPrefix(8)
	PoliciesKey     = collections.NewPrefix(9)
	LastPolicyKey   = collections.NewPrefix(10)
	PausesKey       = collections.NewPrefix(11)
	ClosesKey       = collections.NewPrefix(12)
	AwardsKey       = collections.NewPrefix(13)
	OpenAwardsKey   = collections.NewPrefix(14)
	DriftsKey       = collections.NewPrefix(15)
	CreditsKey      = collections.NewPrefix(16)
	ReleasesKey     = collections.NewPrefix(17)
	OperationsKey   = collections.NewPrefix(18)
)

// CommunityPool is the community pool's ledger. A bank transfer to its account
// would not be a credit.
type CommunityPool interface {
	Balance(ctx context.Context, denom string) (sdkmath.LegacyDec, error)
	FundCommunityPool(ctx context.Context, amount sdk.Coins, sender sdk.AccAddress) error
}
