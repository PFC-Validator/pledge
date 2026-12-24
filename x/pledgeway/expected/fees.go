package expected

import (
	sdk "github.com/cosmos/cosmos-sdk/types"

	fees "github.com/terra-money/core/v2/x/fees/types"
)

// Fees is one module's handle on x/fees. The keeper makes it for a named
// module, which overwrites Charge.Module.
//
// Without a schedule every action is free: the methods then move nothing. The
// module that owns an effect calls them in the transaction of the effect and
// returns their errors, so that the effect, its fee and the receipt commit
// together or not at all.
//
// A fee is always added to the basis and paid from the payer's own account. It
// is never taken out of the basis, a vault or a reservation. The caller says in
// Charge.Protected how much of the payer's balance is spoken for.
type Fees interface {
	// Quote prices an effect now and changes nothing. feeDenom chooses among
	// fixed prices, and is otherwise the denom of the basis.
	Quote(ctx sdk.Context, action, instance string, basis sdk.Coin, feeDenom string) (fees.Quote, error)
	// Collect takes the fee of an effect that settles in this transaction. The
	// same request again returns the first receipt with replayed set. A free
	// effect leaves no receipt.
	Collect(ctx sdk.Context, charge fees.Charge) (receipt fees.Receipt, replayed bool, err error)
	// Reserve holds the fee of an effect whose outcome comes later. Call it
	// before anything irreversible is submitted. Charge.Fill stays empty and
	// Charge.Basis is the most that can settle. A free effect is recorded too.
	Reserve(ctx sdk.Context, charge fees.Charge) (r fees.Reservation, replayed bool, err error)
	// Settle and Release end a reservation, once. The caller has authenticated
	// the outcome. An outcome that is not known yet leaves the reservation.
	Settle(ctx sdk.Context, operation string, basis sdk.Coin) (receipt fees.Receipt, replayed bool, err error)
	Release(ctx sdk.Context, operation string) (receipt fees.Receipt, replayed bool, err error)
}
