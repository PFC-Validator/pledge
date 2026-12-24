// Package types holds the liquidation queue's state, messages and limits.
package types

import (
	"math/big"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
)

const (
	ModuleName = "liquidationqueue"
	StoreKey   = ModuleName
	// ModuleVersion is written to every event.
	ModuleVersion = "1"

	// BasisPoints is one, in hundredths of a percent.
	BasisPoints = 10_000
	// MaxDelaySeconds bounds a wait, so that sums of times cannot overflow.
	MaxDelaySeconds = 365 * 24 * 3600
)

// Actions in x/policy.
const (
	ActionBid    = "liquidationqueue.bid"
	ActionPayout = "liquidationqueue.payout"
)

var (
	// ShareUnit is how many shares the first unit of a round's funds gets, so
	// that a share is worth far less than one unit.
	ShareUnit = power(20)
	// IndexUnit scales the collateral for each share.
	IndexUnit = power(116)
	// MaxShareGrowth and MaxIndex end a round before its numbers could grow
	// past 256 bits. The bids keep what is theirs.
	MaxShareGrowth = power(52)
	MaxIndex       = power(240)
)

func power(n uint) sdkmath.Int {
	return sdkmath.NewIntFromBigInt(new(big.Int).Lsh(big.NewInt(1), n))
}

var (
	ParamsKey     = collections.NewPrefix(1)
	QueuesKey     = collections.NewPrefix(2)
	RoundsKey     = collections.NewPrefix(3)
	CurrentKey    = collections.NewPrefix(4)
	BidsKey       = collections.NewPrefix(5)
	OpenBidsKey   = collections.NewPrefix(6)
	DueKey        = collections.NewPrefix(7)
	FillsKey      = collections.NewPrefix(8)
	OperationsKey = collections.NewPrefix(9)
)

func invalid(format string, args ...any) error {
	return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, format, args...)
}
