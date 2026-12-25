// Package types holds the incentive distributor's state, messages and
// arithmetic.
package types

import (
	"math/big"

	"cosmossdk.io/collections"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
)

const (
	ModuleName = "incentives"
	StoreKey   = ModuleName
	// ModuleVersion is written to every event.
	ModuleVersion = "1"

	// MaxIDLength bounds each half of a program ID, as in the LP book.
	MaxIDLength = 40
	// MaxFundingID bounds an operation ID or the leg of a harvest.
	MaxFundingID = 160
	// BasisPoints is the whole.
	BasisPoints = 10_000
	// MaxBlocks bounds an epoch and a notice, about three years of blocks.
	MaxBlocks = 1 << 24
)

var (
	// Scale is one whole unit of an asset in the accounts of what was earned.
	Scale = sdkmath.NewIntFromBigInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil))
	// MaxAmount bounds one amount, so that sums cannot overflow.
	MaxAmount = sdkmath.NewIntFromBigInt(new(big.Int).Lsh(big.NewInt(1), 128))
	// MaxStaked bounds the stake of one gauge. Below Scale, the smallest step
	// of the index is worth less than one unit for all stakers together.
	MaxStaked = Scale.SubRaw(1)
)

var (
	ParamsKey     = collections.NewPrefix(1)
	ProgramsKey   = collections.NewPrefix(2)
	GaugesKey     = collections.NewPrefix(3)
	PositionsKey  = collections.NewPrefix(4)
	BudgetsKey    = collections.NewPrefix(5)
	FundingsKey   = collections.NewPrefix(6)
	ReceiptsKey   = collections.NewPrefix(7)
	OperationsKey = collections.NewPrefix(8)
)

// Event types.
const (
	EventProgramCreated = "IncentiveProgramCreated"
	EventProgramChanged = "IncentiveProgramChanged"
	EventGaugeAdded     = "IncentiveGaugeAdded"
	EventGaugeRetired   = "IncentiveGaugeRetired"
	EventPlanScheduled  = "IncentivePlanScheduled"
	EventBudgetFunded   = "IncentiveBudgetFunded"
	EventBudgetReturned = "IncentiveBudgetReturned"
	EventScoresNotUsed  = "IncentiveScoresNotUsed"
	EventEpochOpened    = "IncentiveEpochOpened"
	EventStaked         = "IncentiveStaked"
	EventUnstaked       = "IncentiveUnstaked"
	EventClaimed        = "IncentiveClaimed"
)

// Address holds the stakes and the budgets.
func Address() sdk.AccAddress { return authtypes.NewModuleAddress(ModuleName) }
