package keeper

import (
	"errors"
	"slices"
	"strconv"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/alliancelp/types"
	operationalrisktypes "github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	policytypes "github.com/terra-money/core/v2/x/policy/types"
)

// OpenPosition lets an account use a venue.
func (k *Keeper) OpenPosition(ctx sdk.Context, account, venue string) (types.Position, error) {
	p, err := k.GetPosition(ctx, account, venue)
	if err == nil || !errors.Is(err, pledgeway.ErrNotFound) {
		return p, err
	}
	a, _, err := k.deployable(ctx, account, venue)
	if err != nil {
		return p, err
	}
	p = types.Position{Account: account, Venue: venue, Scope: types.PositionScope(account, venue), Shares: sdkmath.ZeroInt(), NextLot: 1}
	return p, atomic(ctx, func(ctx sdk.Context) error {
		if err := k.policy.ClaimScope(ctx, p.Scope, sdk.MustAccAddressFromBech32(a.Owner)); err != nil {
			return err
		}
		return k.Positions.Set(ctx, collections.Join(account, venue), p)
	})
}

// deployable returns an account and a venue that may take new exposure.
func (k *Keeper) deployable(ctx sdk.Context, account, venue string) (types.Account, types.Venue, error) {
	a, err := k.GetAccount(ctx, account)
	if err != nil {
		return a, types.Venue{}, err
	}
	v, err := k.GetVenue(ctx, venue)
	if err != nil {
		return a, v, err
	}
	if a.State != types.AccountState_ACCOUNT_STATE_OPEN {
		return a, v, errorsmod.Wrapf(pledgeway.ErrState, "account %s is winding down", a.Id)
	}
	if v.State != types.VenueState_VENUE_STATE_ACTIVE {
		return a, v, errorsmod.Wrapf(pledgeway.ErrState, "venue %s is retired", v.Id)
	}
	return a, v, nil
}

// openPool is poolOf for a pool that takes new liquidity and trades.
func (k *Keeper) openPool(ctx sdk.Context, v types.Venue) (types.Pool, expected.LiquidityVenue, error) {
	p, adapter, err := k.poolOf(ctx, v)
	if err == nil && !p.Open {
		err = errorsmod.Wrapf(pledgeway.ErrHeld, "the pool of venue %s takes no new liquidity", v.Id)
	}
	return p, adapter, err
}

// authorize asks x/policy and then x/operationalrisk about coins that leave
// for a pool.
func (k *Keeper) authorize(ctx sdk.Context, move expected.LiquidityMove, v types.Venue, scope, action string, coins sdk.Coins, reserve bool) ([]string, error) {
	if err := pledgeway.ValidateID(move.Operation, pledgeway.MaxOperationIDLength); err != nil {
		return nil, err
	}
	operation := types.ModuleName + "/" + action + "/" + move.Account + "/" + move.Operation
	charges := make([]string, len(coins))
	amounts := make([]operationalrisktypes.Amount, len(coins))
	for i, c := range coins {
		charges[i], amounts[i] = operation+"/"+c.Denom, operationalrisktypes.Amount{Measure: c.Denom, Amount: c.Amount}
		if err := expected.AuthorizeLiquidity(ctx, k.policy, policytypes.Action{
			Scope: scope, Action: action, Principal: move.Principal, Signer: move.Signer,
			Denom: c.Denom, Amount: c.Amount, Recipient: v.Address, Operation: charges[i],
		}, reserve); err != nil {
			return nil, err
		}
	}
	_, replayed, err := k.risk.AuthorizeAndConsume(ctx, operationalrisktypes.Request{
		Scope: operationalrisktypes.ScopeID(operationalrisktypes.TypePool, v.Id), Action: action, Operation: operation,
		Amounts: amounts, Terms: []byte(v.Address),
	})
	if err == nil && replayed {
		err = errorsmod.Wrapf(pledgeway.ErrState, "%s was charged before and left no lot", operation)
	}
	return charges, err
}

// Provide deploys at most max as a new lot.
func (k *Keeper) Provide(ctx sdk.Context, move expected.LiquidityMove, max sdk.Coins) (types.Lot, error) {
	var lot types.Lot
	err := atomic(ctx, func(ctx sdk.Context) (err error) {
		lot, err = k.provide(ctx, move, max)
		return err
	})
	if err != nil {
		return types.Lot{}, err
	}
	return lot, nil
}

func (k *Keeper) provide(ctx sdk.Context, move expected.LiquidityMove, max sdk.Coins) (types.Lot, error) {
	fail := func(err error) (types.Lot, error) { return types.Lot{}, err }
	if err := types.ValidateCoins(max); err != nil {
		return fail(err)
	}
	a, v, err := k.deployable(ctx, move.Account, move.Venue)
	if err != nil {
		return fail(err)
	}
	p, err := k.GetPosition(ctx, a.Id, v.Id)
	if err != nil {
		return fail(err)
	}
	params, err := k.Params.Get(ctx)
	if err != nil {
		return fail(err)
	}
	open, err := k.openLots(ctx, a.Id, v.Id)
	if err != nil {
		return fail(err)
	}
	if len(open) >= int(params.MaxLots) {
		return fail(errorsmod.Wrapf(pledgeway.ErrLimit, "position %s has %d open lots", p.Scope, len(open)))
	}
	_, adapter, err := k.openPool(ctx, v)
	if err != nil {
		return fail(err)
	}
	used, quoted, err := adapter.Quote(ctx, v.Pool, max)
	if err != nil {
		return fail(err)
	}
	if err := types.ValidateCoins(used); err != nil {
		return fail(err)
	}
	if !slices.Equal(denomsOf(used), v.Denoms) || !used.IsAllLTE(max) || !quoted.IsPositive() {
		return fail(errorsmod.Wrapf(sdkerrors.ErrLogic, "venue %s quoted %s for at most %s", v.Id, used, max))
	}
	holds, err := k.authorize(ctx, move, v, p.Scope, expected.ActionProvide, used, true)
	if err != nil {
		return fail(err)
	}
	for _, c := range used {
		if err := k.change(ctx, a.Id, c.Denom, func(b *types.Balance) { b.Idle = b.Idle.Sub(c.Amount) }); err != nil {
			return fail(err)
		}
	}
	shares, err := k.exchange(ctx, a.Id, v, adapter, used, func(holder sdk.AccAddress) error {
		_, err := adapter.Provide(ctx, holder, v.Pool, used)
		return err
	})
	if err != nil {
		return fail(err)
	}
	if shares.LT(quoted) || shares.GT(types.MaxAmount) {
		return fail(mismatch("the deposit", shares, quoted))
	}
	after, _, err := k.poolOf(ctx, v)
	if err != nil {
		return fail(err)
	}
	lot := types.Lot{
		Account: a.Id, Venue: v.Id, Lot: p.NextLot, TermsVersion: a.TermsVersion, Principal: move.Principal, Operation: move.Operation,
		Provided: used, InitialShares: shares, Shares: shares, Protected: after.Protect(shares),
		Fees: sdkmath.ZeroInt(), FeeIndex: after.FeeIndex, Holds: holds, Height: ctx.BlockHeight(),
	}
	p.NextLot++
	p.Shares, p.Provided = p.Shares.Add(shares), p.Provided.Add(used...)
	if err := k.Positions.Set(ctx, collections.Join(a.Id, v.Id), p); err != nil {
		return fail(err)
	}
	if err := k.setLot(ctx, lot); err != nil {
		return fail(err)
	}
	emit(ctx, types.EventProvided, a.Id, "operation_id", move.Operation, "venue", v.Id, "lot", strconv.FormatUint(lot.Lot, 10),
		"principal", move.Principal, "amount", used.String(), "shares", shares.String(), "simulated", strconv.FormatBool(v.Simulated))
	return lot, nil
}

// exchange runs a deposit and returns the shares it gave. The coins that left
// must be exactly those the ledger gave up.
func (k *Keeper) exchange(ctx sdk.Context, account string, v types.Venue, adapter expected.LiquidityVenue, out sdk.Coins, do func(sdk.AccAddress) error) (sdkmath.Int, error) {
	c := custodyOf(k, account)
	before, err := adapter.Shares(ctx, c.address, v.Pool)
	if err != nil {
		return before, err
	}
	moved, err := c.moved(ctx, v.Denoms, func() error { return do(c.address) })
	if err != nil {
		return before, err
	}
	for i, denom := range v.Denoms {
		if left := moved[i].Neg(); !left.Equal(out.AmountOf(denom)) {
			return before, mismatch("venue "+v.Id, left.String()+denom, out)
		}
	}
	after, err := adapter.Shares(ctx, c.address, v.Pool)
	if err != nil {
		return after, err
	}
	return after.Sub(before), nil
}

// redeem burns shares and returns what arrived. Nothing else may leave.
func (k *Keeper) redeem(ctx sdk.Context, account string, v types.Venue, adapter expected.LiquidityVenue, shares sdkmath.Int) (sdk.Coins, error) {
	c := custodyOf(k, account)
	before, err := adapter.Shares(ctx, c.address, v.Pool)
	if err != nil {
		return nil, err
	}
	received, err := k.receive(ctx, c, v, func() error { return adapter.Withdraw(ctx, c.address, v.Pool, shares) })
	if err != nil {
		return nil, err
	}
	after, err := adapter.Shares(ctx, c.address, v.Pool)
	if err != nil {
		return nil, err
	}
	if burned := before.Sub(after); !burned.Equal(shares) {
		return nil, mismatch("the withdrawal", burned, shares)
	}
	return received, nil
}

func (k *Keeper) receive(ctx sdk.Context, c custody, v types.Venue, do func() error) (sdk.Coins, error) {
	moved, err := c.moved(ctx, v.Denoms, do)
	if err != nil {
		return nil, err
	}
	var received sdk.Coins
	for i, denom := range v.Denoms {
		if moved[i].IsNegative() || moved[i].GT(types.MaxAmount) {
			return nil, mismatch("venue "+v.Id, moved[i].String()+denom, "a payment")
		}
		received = append(received, sdk.NewCoin(denom, moved[i]))
	}
	return sdk.NewCoins(received...), nil
}

// Convert sells idle funds. The caller judges the price.
func (k *Keeper) Convert(ctx sdk.Context, move expected.LiquidityMove, in sdk.Coin, denom string) (sdk.Coin, error) {
	var got sdk.Coin
	err := atomic(ctx, func(ctx sdk.Context) (err error) {
		got, err = k.convert(ctx, move, in, denom)
		return err
	})
	if err != nil {
		return sdk.Coin{}, err
	}
	return got, nil
}

func (k *Keeper) convert(ctx sdk.Context, move expected.LiquidityMove, in sdk.Coin, denom string) (sdk.Coin, error) {
	fail := func(err error) (sdk.Coin, error) { return sdk.Coin{}, err }
	if err := types.ValidateCoin(in); err != nil {
		return fail(err)
	}
	a, v, err := k.deployable(ctx, move.Account, move.Venue)
	if err != nil {
		return fail(err)
	}
	if in.Denom == denom || !slices.Contains(v.Denoms, in.Denom) || !slices.Contains(v.Denoms, denom) {
		return fail(errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "venue %s does not trade %s for %.80q", v.Id, in.Denom, denom))
	}
	_, adapter, err := k.openPool(ctx, v)
	if err != nil {
		return fail(err)
	}
	if _, err := k.authorize(ctx, move, v, a.Id, expected.ActionConvert, sdk.NewCoins(in), false); err != nil {
		return fail(err)
	}
	if err := k.change(ctx, a.Id, in.Denom, func(b *types.Balance) { b.Idle, b.Sold = b.Idle.Sub(in.Amount), b.Sold.Add(in.Amount) }); err != nil {
		return fail(err)
	}
	c := custodyOf(k, a.Id)
	moved, err := c.moved(ctx, []string{in.Denom, denom}, func() error {
		return adapter.Swap(ctx, c.address, v.Pool, in, sdkmath.OneInt())
	})
	if err != nil {
		return fail(err)
	}
	got := sdk.Coin{Denom: denom, Amount: moved[1]}
	if !moved[0].Neg().Equal(in.Amount) || types.ValidateCoin(got) != nil {
		return fail(mismatch("the conversion", moved[0].Neg().String()+in.Denom+" for "+got.String(), in))
	}
	if err := k.change(ctx, a.Id, denom, func(b *types.Balance) {
		b.Idle, b.Bought = b.Idle.Add(got.Amount), b.Bought.Add(got.Amount)
	}); err != nil {
		return fail(err)
	}
	emit(ctx, types.EventConverted, a.Id, "operation_id", move.Operation, "venue", v.Id, "principal", move.Principal,
		"sold", in.String(), "bought", got.String(), "simulated", strconv.FormatBool(v.Simulated))
	return got, nil
}

// Withdraw takes shares back in kind into the idle balance. It asks no policy
// and no price, because capital only comes home by it.
func (k *Keeper) Withdraw(ctx sdk.Context, account, venue string, shares sdkmath.Int) (sdk.Coins, error) {
	var received sdk.Coins
	err := atomic(ctx, func(ctx sdk.Context) (err error) {
		received, err = k.withdraw(ctx, account, venue, shares)
		return err
	})
	if err != nil {
		return nil, err
	}
	return received, nil
}

func (k *Keeper) withdraw(ctx sdk.Context, account, venue string, shares sdkmath.Int) (sdk.Coins, error) {
	p, err := k.GetPosition(ctx, account, venue)
	if err != nil {
		return nil, err
	}
	if err := types.ValidateAmount(shares); err != nil {
		return nil, err
	}
	if shares.GT(p.Shares) {
		return nil, errorsmod.Wrapf(pledgeway.ErrInsufficient, "position %s has %s shares, not %s", p.Scope, p.Shares, shares)
	}
	v, err := k.GetVenue(ctx, venue)
	if err != nil {
		return nil, err
	}
	pool, adapter, err := k.poolOf(ctx, v)
	if err != nil {
		return nil, err
	}
	lots, err := k.openLots(ctx, account, venue)
	if err != nil {
		return nil, err
	}
	if v.FeeMode == types.FeeMode_FEE_MODE_CLAIMABLE {
		// Before the shares go, because a venue may forget who had them. A claim
		// that fails must not keep the capital in the pool.
		err := contained(ctx, claimGas, func(ctx sdk.Context) error {
			_, err := k.claim(ctx, account, v, adapter)
			return err
		})
		if p.FeesOwed = err != nil; p.FeesOwed {
			k.log(ctx, "fees stay in the venue", "account", account, "venue", venue, "error", err)
			emit(ctx, types.EventFeesOwed, account, "venue", venue, "simulated", strconv.FormatBool(v.Simulated))
		}
	}
	left := shares
	for _, lot := range lots {
		part := sdkmath.MinInt(left, lot.Shares)
		if part.IsZero() {
			break
		}
		lot.Checkpoint(pool.FeeIndex)
		lot.Exit(part)
		if err := k.setLot(ctx, lot); err != nil {
			return nil, err
		}
		left = left.Sub(part)
	}
	if !left.IsZero() {
		return nil, errorsmod.Wrapf(sdkerrors.ErrLogic, "the lots of %s do not add up to its shares", p.Scope)
	}
	received, err := k.redeem(ctx, account, v, adapter, shares)
	if err != nil {
		return nil, err
	}
	p.Shares, p.Withdrawn = p.Shares.Sub(shares), p.Withdrawn.Add(received...)
	if err := k.Positions.Set(ctx, collections.Join(account, venue), p); err != nil {
		return nil, err
	}
	emit(ctx, types.EventWithdrawn, account, "venue", venue, "shares", shares.String(), "amount", received.String(),
		"simulated", strconv.FormatBool(v.Simulated))
	return received, k.addIdle(ctx, account, received)
}

// Unwind withdraws, and sends the proceeds on when asked to. On a position
// without shares it collects the fees that were left behind.
func (k *Keeper) Unwind(ctx sdk.Context, msg *types.MsgUnwind) (*types.MsgUnwindResponse, error) {
	a, err := k.unwinding(ctx, msg.Account, msg.Signer)
	if err != nil {
		return nil, err
	}
	shares := msg.Shares
	if shares.IsNil() || shares.IsZero() {
		p, err := k.GetPosition(ctx, a.Id, msg.Venue)
		if err != nil {
			return nil, err
		}
		if p.Shares.IsZero() && p.FeesOwed {
			_, err := k.Collect(ctx, a.Id, msg.Venue)
			return new(types.MsgUnwindResponse), err
		}
		shares = p.Shares
	}
	res := new(types.MsgUnwindResponse)
	return res, atomic(ctx, func(ctx sdk.Context) error {
		if res.Received, err = k.withdraw(ctx, a.Id, msg.Venue, shares); err != nil {
			return err
		}
		if !msg.Return && a.State == types.AccountState_ACCOUNT_STATE_OPEN {
			return nil
		}
		// The funds are out of the pool either way. Return tries again.
		if err := nested(ctx, func(ctx sdk.Context) error { return k.returnIdle(ctx, a.Id, res.Received) }); err != nil {
			k.log(ctx, "unwound funds stay idle", "account", a.Id, "error", err)
			return nil
		}
		res.Returned = true
		return nil
	})
}

func (k *Keeper) log(ctx sdk.Context, msg string, args ...any) {
	ctx.Logger().With("module", "x/"+types.ModuleName).Info(msg, args...)
}

func lotID(l types.Lot) lotKey { return collections.Join3(l.Account, l.Venue, l.Lot) }

// setLot stores a lot. One without shares is closed, and the capacity it held
// goes back to the policy.
func (k *Keeper) setLot(ctx sdk.Context, l types.Lot) error {
	if l.Shares.IsPositive() {
		if err := k.OpenLots.Set(ctx, lotID(l)); err != nil {
			return err
		}
		return k.Lots.Set(ctx, lotID(l), l)
	}
	l.ClosedHeight = ctx.BlockHeight()
	for _, hold := range l.Holds {
		// Nothing about a limit may stand in the way of an exit.
		if err := nested(ctx, func(ctx sdk.Context) error { return k.policy.ReleaseBudget(ctx, hold) }); err != nil {
			k.log(ctx, "a policy limit was not given back", "operation", hold, "error", err)
			emit(ctx, types.EventHoldNotReleased, l.Account, "operation_id", hold)
		}
	}
	if err := k.OpenLots.Remove(ctx, lotID(l)); err != nil {
		return err
	}
	return k.Lots.Set(ctx, lotID(l), l)
}

// openLots lists the lots with shares, oldest first.
func (k *Keeper) openLots(ctx sdk.Context, account, venue string) ([]types.Lot, error) {
	it, err := k.OpenLots.Iterate(ctx, collections.NewSuperPrefixedTripleRange[string, string, uint64](account, venue))
	if err != nil {
		return nil, err
	}
	keys, err := it.Keys()
	if err != nil {
		return nil, err
	}
	lots := make([]types.Lot, len(keys))
	for i, key := range keys {
		if lots[i], err = k.Lots.Get(ctx, key); err != nil {
			return nil, err
		}
	}
	return lots, nil
}

func (k *Keeper) positionsOf(ctx sdk.Context, account string) ([]types.Position, error) {
	it, err := k.Positions.Iterate(ctx, collections.NewPrefixedPairRange[string, string](account))
	if err != nil {
		return nil, err
	}
	return it.Values()
}
