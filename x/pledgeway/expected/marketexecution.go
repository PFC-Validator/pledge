package expected

import (
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	collateral "github.com/terra-money/core/v2/x/collateral/types"
	intents "github.com/terra-money/core/v2/x/intents/types"
)

const (
	// HandlerOrder, HandlerQuote and HandlerAccept are the intent handlers of
	// x/marketexecution, and the collateral handlers of the reservations that
	// back those intents.
	HandlerOrder  = "marketexecution.order"
	HandlerQuote  = "marketexecution.quote"
	HandlerAccept = "marketexecution.accept"
	// HandlerSettleBatch is the x/topics handler that settles a batch. Its body
	// is a marketexecution.SettleCommand.
	HandlerSettleBatch = "marketexecution.settle"

	// ActionMarketSettle is judged in the scope of a market for each batch.
	ActionMarketSettle = "marketexecution.settle"
)

// OrderFunds is x/collateral, for a module that settles from reservations and
// hands back what an order did not use.
type OrderFunds interface {
	Collateral
	// Release returns a reservation's remainder to its vault, for the vault's
	// owner. The reservation's guard has to consent.
	Release(ctx sdk.Context, msg *collateral.MsgRelease) (sdkmath.Int, error)
	// Deposit puts back what an order did not spend, for the vault's owner.
	Deposit(ctx sdk.Context, msg *collateral.MsgDeposit) (*collateral.MsgDepositResponse, error)
}

// OrderIntents is the part of x/intents that a settlement uses.
type OrderIntents interface {
	GetIntent(ctx sdk.Context, id string) (intents.Intent, error)
	GetType(ctx sdk.Context, name string, version uint32) (intents.IntentType, error)
	Fill(ctx sdk.Context, executor string, c intents.FillCommand) (fill intents.Fill, existing bool, err error)
	// Cancel closes what is left of an intent. The caller has to know that the
	// principal wants it.
	Cancel(ctx sdk.Context, principal, id string) (sdkmath.Int, error)
}

// TradeFees is the governed community fee on trades.
type TradeFees interface {
	// TradeFee returns the schedule for orders that are signed now. An order
	// that was signed at another rate is not settled.
	TradeFee(ctx sdk.Context, market string) (revision uint64, bps uint32, err error)
	// CreditTradeFee sends a fee from an account to the community pool, or
	// fails unless all of it left the account. It is called for every fill,
	// also when rounding leaves no fee.
	CreditTradeFee(ctx sdk.Context, from sdk.AccAddress, fee TradeFeeCredit) error
}

// TradeFeeCredit is the fee of one fill.
type TradeFeeCredit struct {
	Market string
	// Operation is the intent that pays and Fill its fill.
	Operation string
	Fill      string
	Revision  uint64
	Basis     sdk.Coin
	Amount    sdkmath.Int
}
