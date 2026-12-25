// Package types holds the marketexecution module's state, messages and limits,
// and the rules by which a book is matched.
package types

import (
	"math/big"

	"cosmossdk.io/collections"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/address"
)

const (
	// ModuleName names the module and its store.
	ModuleName = "marketexecution"
	StoreKey   = ModuleName
	// ModuleVersion is written to every event.
	ModuleVersion = "1"

	// BasisPoints is one whole.
	BasisPoints = 10_000
	// MaxLots and MaxPrice bound an order, so that no sum over a batch can
	// overflow.
	MaxLots  = 1 << 48
	MaxPrice = 1 << 48
	// MaxBatchBlocks bounds the time between a market's batches.
	MaxBatchBlocks = 1_000_000
	// ReadFactor times the orders that a batch may have is how many of each side
	// it reads to find them.
	ReadFactor = 5
	// MaxBlockBatches is how many batches of a run one block takes. An order
	// that crosses waits for one block per MaxBlockBatches times MaxBatchOrders
	// orders that were in front of it when the run began, and for no others.
	MaxBlockBatches = 10
	// CollectGas bounds what the payment of one order can cost whoever searches
	// for a price. It is more than twice the usual cost. A trader can make the
	// rules of a vault so long that it takes more, and does not take part then.
	CollectGas = 300_000
	// QuoteFillID names the one fill of a quote or an acceptance.
	QuoteFillID = "trade"
	// CollectFillID names the one fill of an order that is collected in advance.
	CollectFillID = "collect"
	// QuoteMarket is the market that the fee schedule sees for quoted trades.
	// It is no market's ID, because it has no namespace.
	QuoteMarket = "rfq"
)

// maxBits bounds an amount of coins, as in x/collateral.
const maxBits = 128

// MaxAmount is 2^128.
var MaxAmount = sdkmath.NewIntFromBigInt(new(big.Int).Lsh(big.NewInt(1), maxBits))

// ClearingAddress is where the two sides of a trade meet. Reservations name it
// as their beneficiary. No key can sign for it, and nothing stays there after a
// settlement.
func ClearingAddress() sdk.AccAddress { return address.Module(ModuleName, []byte("clearing")) }

var (
	ParamsKey          = collections.NewPrefix(1)
	MarketsKey         = collections.NewPrefix(2)
	OrdersKey          = collections.NewPrefix(3)
	OrdersByAccountKey = collections.NewPrefix(4)
	BookKey            = collections.NewPrefix(5)
	BatchesKey         = collections.NewPrefix(6)
	FillsKey           = collections.NewPrefix(7)
	FillsByOrderKey    = collections.NewPrefix(8)
	TradesKey          = collections.NewPrefix(9)
	CancelMarksKey     = collections.NewPrefix(10)
	UsesKey            = collections.NewPrefix(11)
)

// Event types and attributes.
const (
	EventMarketCreated  = "MarketCreated"
	EventMarketPaused   = "MarketPaused"
	EventMinLotsSet     = "MinLotsSet"
	EventOrderAccepted  = "OrderAccepted"
	EventOrderClosed    = "OrderClosed"
	EventOrderSuspended = "OrderSuspended"
	EventOrderResumed   = "OrderResumed"
	EventOrderCollected = "OrderCollected"
	EventOrderReturned  = "OrderReturned"
	EventCancelMarked   = "CancelMarked"
	EventBatchSettled   = "BatchSettled"
	EventTradeSettled   = "TradeSettled"
	EventQuoteSettled   = "QuoteSettled"

	AttributeModuleVersion = "module_version"
	AttributeObjectID      = "object_id"
	AttributeOperationID   = "operation_id"
	AttributePrincipal     = "principal"
	AttributeMarket        = "market"
	AttributeSide          = "side"
	AttributeLots          = "lots"
	AttributePrice         = "price"
	AttributeSequence      = "sequence"
	AttributeState         = "state"
	AttributeReason        = "reason"
	AttributeBatch         = "batch"
	AttributeDigest        = "digest"
	AttributeExecutor      = "executor"
	AttributeSpent         = "spent"
	AttributeReceived      = "received"
	AttributeFee           = "fee"
	AttributeFeeRevision   = "fee_revision"
	AttributeFilled        = "filled"
	AttributeQuote         = "quote"
	AttributeNet           = "net"
	AttributePaused        = "paused"
	AttributeAmount        = "amount"
	AttributeRecipient     = "recipient"
)

// Reasons for which an order is suspended. Clients match on them, so they
// never change.
const (
	ReasonExpired         = "expired"
	ReasonFeeChanged      = "fee_changed"
	ReasonReservation     = "reservation_insufficient"
	ReasonBeneficiary     = "beneficiary_blocked"
	ReasonSettlementFails = "settlement_failed"
	ReasonNotCollected    = "payment_failed"
	ReasonTooSmall        = "below_market_minimum"
	ReasonMinimumNotMet   = "minimum_not_met"
)
