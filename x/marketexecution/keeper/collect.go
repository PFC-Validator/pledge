package keeper

import (
	"encoding/hex"
	"errors"
	"fmt"

	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	collateral "github.com/terra-money/core/v2/x/collateral/types"
	intents "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/marketexecution/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

// readPaid is read for a search: nobody has a say in what trades, in who is left
// out or in the price before they have paid. Orders that do not pay, that cannot
// be settled or that are left out leave the book, so that all orders in front of
// one that has paid have paid too.
//
// One step handles as many orders as a batch may have on one side. Then the book
// is unfinished, and the next step goes on.
func (k *Keeper) readPaid(ctx sdk.Context, m types.Market, b *book, s *types.PriceSearch) error {
	for {
		if err := errors.Join(k.fill(ctx, m, b, &b.bids), k.fill(ctx, m, b, &b.asks)); err != nil {
			return err
		}
		if err := k.takeOut(ctx, b, append(b.bids.unsettleable, b.asks.unsettleable...)); err != nil || b.unfinished {
			return err
		}
		b.bids.unsettleable, b.asks.unsettleable = nil, nil
		left, again, err := k.judge(ctx, m, b, s)
		if err != nil || b.unfinished {
			return err
		}
		if again {
			continue
		}
		if err := k.takeOut(ctx, b, left); err != nil || b.unfinished || len(left) == 0 {
			return err
		}
	}
}

// judge finds the orders that the rules leave out. It has to be done again if
// one of those that this rests on did not pay.
func (k *Keeper) judge(ctx sdk.Context, m types.Market, b *book, s *types.PriceSearch) (left []removal, again bool, err error) {
	bids, asks := b.bids.entries, b.asks.entries
	for {
		orders, out := s.Decisive(bids, asks)
		if again, err = k.collectAll(ctx, m, b, orders); err != nil || again || out == "" {
			return left, again, err
		}
		left = append(left, removal{out, types.ReasonMinimumNotMet})
		bids, asks = without(bids, out), without(asks, out)
	}
}

// collectAll takes the coins of the orders that have not paid. Policies,
// budgets, the vault and the transfer itself have judged an order after that,
// and its principal has no way back.
func (k *Keeper) collectAll(ctx sdk.Context, m types.Market, b *book, orders []types.Entry) (dropped bool, err error) {
	for _, e := range orders {
		if b.paid[e.ID] {
			continue
		}
		if b.exhausted() {
			return false, nil
		}
		if err := k.collect(ctx, m, e.ID, b.executor); err == nil {
			b.paid[e.ID] = true
			continue
		}
		if err := k.suspend(ctx, removal{e.ID, types.ReasonNotCollected}); err != nil {
			return false, err
		}
		b.drop(e.ID)
		dropped = true
	}
	return dropped, nil
}

func (k *Keeper) takeOut(ctx sdk.Context, b *book, orders []removal) error {
	for _, r := range orders {
		if b.exhausted() {
			return nil
		}
		b.drop(r.order)
		// What an earlier step found for an order stands.
		if r.reason == types.ReasonMinimumNotMet && (r.order == b.bids.begun || r.order == b.asks.begun) {
			continue
		}
		if err := k.suspend(ctx, r); err != nil {
			return err
		}
	}
	return nil
}

// exhausted counts one more order, if the step has room for it.
func (b *book) exhausted() bool {
	b.unfinished = b.handled >= b.most
	b.handled++
	return b.unfinished
}

// collect fills an order's intent with all that it can cost.
func (k *Keeper) collect(ctx sdk.Context, m types.Market, id, executor string) error {
	o, err := k.order(ctx, id)
	if err != nil {
		return err
	}
	if err := k.checkRecipient(o.Terms.Beneficiary); err != nil {
		return err
	}
	most, err := o.Terms.MaxDebit(m)
	if err != nil {
		return err
	}
	return withGas(ctx, types.CollectGas, func(ctx sdk.Context) error {
		_, _, err := k.intents.Fill(ctx.WithValue(step{}, fillStep{intent: id, collect: true}), executor,
			intents.FillCommand{IntentId: id, FillId: types.CollectFillID, Quantity: most.Amount})
		return err
	})
}

// withGas is atomic with a gas limit of its own, which does not depend on what
// the transaction brought.
func withGas(ctx sdk.Context, limit storetypes.Gas, do func(sdk.Context) error) (err error) {
	meter := storetypes.NewGasMeter(limit)
	defer func() {
		if r := recover(); r != nil {
			switch r.(type) {
			case storetypes.ErrorOutOfGas, storetypes.ErrorGasOverflow:
				err = errorsmod.Wrapf(sdkerrors.ErrOutOfGas, "it takes more than %d", limit)
			default:
				panic(r)
			}
		}
		ctx.GasMeter().ConsumeGas(meter.GasConsumedToLimit(), "limited step")
	}()
	return atomic(ctx.WithGasMeter(meter), do)
}

// collected is the handler's part of collect.
func (k *Keeper) collected(ctx sdk.Context, i intents.Intent, o types.Order, req expected.FillRequest) (collateral.ConsumeReceipt, error) {
	if o.Collected || !i.Remaining.Equal(req.Quantity) || o.Filled > 0 {
		return collateral.ConsumeReceipt{}, errorsmod.Wrapf(pledgeway.ErrState, "order %s can be collected once and in full", o.Id)
	}
	o.Collected, o.Held = true, req.Quantity
	if err := k.Orders.Set(ctx, o.Id, o); err != nil {
		return collateral.ConsumeReceipt{}, err
	}
	emit(ctx, types.EventOrderCollected, o.Id,
		attribute(types.AttributeMarket, o.Terms.Market),
		attribute(types.AttributeAmount, sdk.Coin{Denom: i.Doc.Denom, Amount: req.Quantity}.String()))
	return k.use(ctx, i, orderFunding(o.Terms), req)
}

// payCollected pays out one fill of a collected order, and the rest of its coins
// if it was the last. Nothing that goes wrong for the order stops the others:
// what cannot be handed out is kept for it. It returns how much of the coins
// held for the order was used, and how much of what it bought was kept.
func (k *Keeper) payCollected(ctx sdk.Context, o types.Order, f types.Fill) (used, kept sdkmath.Int, err error) {
	held := o.Held
	o.Held, kept = held.Sub(f.Spent.Amount).Sub(f.Fee), sdkmath.ZeroInt()
	if atomic(ctx, func(ctx sdk.Context) error { return k.pay(ctx, o.Terms.Beneficiary, f.Received) }) != nil {
		kept = f.Received.Amount
		o.Owed = o.Owed.Add(kept)
	}
	if !o.IsOpen() {
		_ = k.giveBack(ctx, &o, f.Spent.Denom)
	}
	if o.IsOpen() {
		return held.Sub(o.Held), kept, k.Orders.Set(ctx, o.Id, o)
	}
	return held.Sub(o.Held), kept, k.setOrder(ctx, o)
}

// giveBack returns what is held for a closed order to its vault.
func (k *Keeper) giveBack(ctx sdk.Context, o *types.Order, denom string) error {
	if !o.Held.IsPositive() {
		return nil
	}
	rest := sdk.Coin{Denom: denom, Amount: o.Held}
	if err := atomic(ctx, func(ctx sdk.Context) error {
		vault, err := k.funds.GetVault(ctx, o.Terms.Vault)
		if err != nil {
			return err
		}
		if err := k.send(ctx, vault.Owner, rest); err != nil {
			return err
		}
		// The owner could have used any one name for a deposit of their own, so a
		// second try in another block gets another.
		id := hex.EncodeToString(pledgeway.Hash([]byte(fmt.Sprintf("return/%s/%d", o.Id, ctx.BlockHeight()))))
		if _, err := k.funds.Deposit(inTransfer(ctx), &collateral.MsgDeposit{Depositor: vault.Owner, OperationId: id, Vault: vault.Id, Amount: rest}); err != nil {
			return err
		}
		emit(ctx, types.EventOrderReturned, o.Id, attribute(types.AttributeOperationID, id),
			attribute(types.AttributeRecipient, vault.Id), attribute(types.AttributeAmount, rest.String()))
		return nil
	}); err != nil {
		return err
	}
	o.Held = sdkmath.ZeroInt()
	return nil
}

// payOwed pays a beneficiary what it could not receive before.
func (k *Keeper) payOwed(ctx sdk.Context, o *types.Order, denom string) error {
	if !o.Owed.IsPositive() {
		return nil
	}
	owed := sdk.Coin{Denom: denom, Amount: o.Owed}
	if err := atomic(ctx, func(ctx sdk.Context) error { return k.pay(ctx, o.Terms.Beneficiary, owed) }); err != nil {
		return err
	}
	emit(ctx, types.EventOrderReturned, o.Id,
		attribute(types.AttributeRecipient, o.Terms.Beneficiary), attribute(types.AttributeAmount, owed.String()))
	o.Owed = sdkmath.ZeroInt()
	return nil
}

// denoms are what an order spends and what it receives.
func (k *Keeper) denoms(ctx sdk.Context, o types.Order) (spends, receives string, err error) {
	m, err := k.market(ctx, o.Terms.Market)
	if o.Terms.Side == types.Side_SIDE_SELL {
		return m.BaseDenom, m.QuoteDenom, err
	}
	return m.QuoteDenom, m.BaseDenom, err
}

// EndCollected closes a collected order whose set is over, and hands out all
// that is kept for it. What cannot be handed out stays, and its principal can
// ask for it with MsgCancelOrder. Other orders do not change. It is for the
// module that had the order collected.
func (k *Keeper) EndCollected(ctx sdk.Context, id string) error {
	return atomic(ctx, func(ctx sdk.Context) error {
		o, err := k.order(ctx, id)
		if err != nil || !o.Collected {
			return err
		}
		if o.IsOpen() {
			o = k.closeOrder(ctx, o, types.OrderState_ORDER_STATE_EXPIRED)
		} else if o.Held.IsZero() && o.Owed.IsZero() {
			return nil
		}
		spends, receives, err := k.denoms(ctx, o)
		if err != nil {
			return err
		}
		_, _ = k.giveBack(ctx, &o, spends), k.payOwed(ctx, &o, receives)
		return k.setOrder(ctx, o)
	})
}

// claim is EndCollected for the principal, from the deadline on. It says what is
// in the way.
func (k *Keeper) claim(ctx sdk.Context, principal string, o types.Order) (returned sdkmath.Int, err error) {
	returned = sdkmath.ZeroInt()
	if o.Principal != principal {
		return returned, errorsmod.Wrap(pledgeway.ErrUnauthorized, "only the principal may cancel an order")
	}
	if o.IsOpen() {
		i, err := k.intents.GetIntent(ctx, o.Id)
		if err != nil {
			return returned, err
		}
		if !i.Doc.Deadline.Reached(ctx) {
			return returned, errorsmod.Wrapf(pledgeway.ErrHeld, "order %s has paid and is being settled. What is left comes back after its deadline", o.Id)
		}
		o = k.closeOrder(ctx, o, types.OrderState_ORDER_STATE_EXPIRED)
	} else if o.Held.IsZero() && o.Owed.IsZero() {
		return returned, errorsmod.Wrapf(pledgeway.ErrState, "order %s is closed", o.Id)
	}
	spends, receives, err := k.denoms(ctx, o)
	if err != nil {
		return returned, err
	}
	before := o
	stuck, unpaid := k.giveBack(ctx, &o, spends), k.payOwed(ctx, &o, receives)
	if err := errors.Join(stuck, unpaid); err != nil && o.Held.Equal(before.Held) && o.Owed.Equal(before.Owed) {
		return returned, err
	}
	return before.Held.Sub(o.Held), k.setOrder(ctx, o)
}

// Invariant requires that the clearing account has what it holds for collected
// orders.
func (k *Keeper) Invariant(ctx sdk.Context) (string, bool) {
	sums := sdk.NewCoins()
	err := k.Orders.Walk(ctx, nil, func(_ string, o types.Order) (bool, error) {
		if !o.Collected || o.Held.IsZero() && o.Owed.IsZero() {
			return false, nil
		}
		spends, receives, err := k.denoms(ctx, o)
		sums = sums.Add(sdk.NewCoins(sdk.NewCoin(spends, o.Held), sdk.NewCoin(receives, o.Owed))...)
		return err != nil, err
	})
	if err != nil {
		return err.Error(), true
	}
	for _, c := range sums {
		if has := k.held(ctx, c.Denom)[0]; has.IsLT(c) {
			return fmt.Sprintf("the clearing account has %s and holds %s for orders", has, c), true
		}
	}
	return "", false
}
