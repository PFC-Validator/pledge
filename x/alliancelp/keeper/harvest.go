package keeper

import (
	"strconv"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/alliancelp/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

// Collect takes the fees that the venue can prove. It returns no harvest when
// there are none.
func (k *Keeper) Collect(ctx sdk.Context, account, venue string) ([]types.Harvest, error) {
	var harvests []types.Harvest
	err := atomic(ctx, func(ctx sdk.Context) (err error) {
		harvests, err = k.collect(ctx, account, venue)
		return err
	})
	if err != nil {
		return nil, err
	}
	return harvests, nil
}

func (k *Keeper) collect(ctx sdk.Context, account, venue string) ([]types.Harvest, error) {
	p, err := k.GetPosition(ctx, account, venue)
	if err != nil {
		return nil, err
	}
	v, err := k.GetVenue(ctx, venue)
	if err != nil {
		return nil, err
	}
	pool, adapter, err := k.poolOf(ctx, v)
	if err != nil {
		return nil, err
	}
	switch v.FeeMode {
	case types.FeeMode_FEE_MODE_CLAIMABLE:
		if p.FeesOwed {
			p.FeesOwed = false
			if err := k.Positions.Set(ctx, collections.Join(account, venue), p); err != nil {
				return nil, err
			}
		}
		return k.claim(ctx, account, v, adapter)
	case types.FeeMode_FEE_MODE_EMBEDDED:
		fees, err := k.burnFees(ctx, p, v, pool, adapter)
		if err != nil || fees.IsZero() {
			return nil, err
		}
		return k.record(ctx, account, v, fees)
	}
	return nil, nil
}

// claim takes what a venue owes in fees, whether or not shares are left.
func (k *Keeper) claim(ctx sdk.Context, account string, v types.Venue, adapter expected.LiquidityVenue) ([]types.Harvest, error) {
	c := custodyOf(k, account)
	fees, err := k.receive(ctx, c, v, func() error { return adapter.Claim(ctx, c.address, v.Pool) })
	if err != nil || fees.IsZero() {
		return nil, err
	}
	return k.record(ctx, account, v, fees)
}

// burnFees redeems the shares of each lot that are proven to be fees.
func (k *Keeper) burnFees(ctx sdk.Context, p types.Position, v types.Venue, pool types.Pool, adapter expected.LiquidityVenue) (sdk.Coins, error) {
	lots, err := k.openLots(ctx, p.Account, p.Venue)
	if err != nil {
		return nil, err
	}
	burn := sdkmath.ZeroInt()
	for i := range lots {
		lots[i].Checkpoint(pool.FeeIndex)
		n := lots[i].Collectable(pool)
		lots[i].Collect(pool, n)
		burn = burn.Add(n)
	}
	// Too few shares to be paid for stay where they are.
	if len(pool.Part(burn)) < len(v.Denoms) {
		return nil, nil
	}
	for _, lot := range lots {
		if err := k.setLot(ctx, lot); err != nil {
			return nil, err
		}
	}
	p.Shares = p.Shares.Sub(burn)
	if err := k.Positions.Set(ctx, collections.Join(p.Account, p.Venue), p); err != nil {
		return nil, err
	}
	return k.redeem(ctx, p.Account, v, adapter, burn)
}

// record splits collected fees and pays what can be paid now.
func (k *Keeper) record(ctx sdk.Context, account string, v types.Venue, fees sdk.Coins) ([]types.Harvest, error) {
	a, terms, err := k.accountTerms(ctx, account)
	if err != nil {
		return nil, err
	}
	harvests := make([]types.Harvest, len(fees))
	for i, fee := range fees {
		treasury, retained, incentive := terms.Split(fee.Amount)
		harvests[i] = types.Harvest{
			Account: account, Sequence: a.NextHarvest, Venue: v.Id, Denom: fee.Denom, Amount: fee.Amount, TermsVersion: terms.Version,
			Treasury: newLeg(ctx, treasury), Retained: newLeg(ctx, retained), Incentive: newLeg(ctx, incentive), Height: ctx.BlockHeight(),
		}
		a.NextHarvest++
		if err := k.change(ctx, account, fee.Denom, func(b *types.Balance) { b.Pending = b.Pending.Add(fee.Amount) }); err != nil {
			return nil, err
		}
		emit(ctx, types.EventCollected, account, "venue", v.Id, "sequence", strconv.FormatUint(harvests[i].Sequence, 10),
			"amount", fee.String(), "terms_version", strconv.FormatUint(terms.Version, 10), "simulated", strconv.FormatBool(v.Simulated))
	}
	if err := k.Accounts.Set(ctx, account, a); err != nil {
		return nil, err
	}
	for i := range harvests {
		if harvests[i], err = k.settle(ctx, harvests[i]); err != nil {
			return nil, err
		}
	}
	return harvests, nil
}

func newLeg(ctx sdk.Context, amount sdkmath.Int) types.Leg {
	if amount.IsZero() {
		return types.Leg{Amount: amount, State: types.LegState_LEG_STATE_SETTLED, SettledHeight: ctx.BlockHeight()}
	}
	return types.Leg{Amount: amount, State: types.LegState_LEG_STATE_PENDING}
}

// settle pays each leg that is still pending, on its own: one destination that
// fails holds up no other, and its part stays pending under the same terms.
func (k *Keeper) settle(ctx sdk.Context, h types.Harvest) (types.Harvest, error) {
	terms, err := k.Terms.Get(ctx, collections.Join(h.Account, h.TermsVersion))
	if err != nil {
		return h, err
	}
	key := collections.Join(h.Account, h.Sequence)
	for _, l := range []struct {
		name string
		leg  *types.Leg
		pay  func(sdk.Context, sdk.Coin) error
	}{
		{"treasury", &h.Treasury, func(ctx sdk.Context, c sdk.Coin) error { return k.pay(ctx, h.Account, terms, c) }},
		{"retained", &h.Retained, func(ctx sdk.Context, c sdk.Coin) error { return k.addIdle(ctx, h.Account, sdk.NewCoins(c)) }},
		{"incentive", &h.Incentive, func(ctx sdk.Context, c sdk.Coin) error { return k.payIncentive(ctx, h, terms, c) }},
	} {
		if l.leg.State != types.LegState_LEG_STATE_PENDING {
			continue
		}
		old, coin := *l.leg, sdk.NewCoin(h.Denom, l.leg.Amount)
		sequence := strconv.FormatUint(h.Sequence, 10)
		err := nested(ctx, func(ctx sdk.Context) error {
			l.leg.State, l.leg.SettledHeight = types.LegState_LEG_STATE_SETTLED, ctx.BlockHeight()
			if err := k.Harvests.Set(ctx, key, h); err != nil {
				return err
			}
			if err := k.change(ctx, h.Account, h.Denom, func(b *types.Balance) { b.Pending = b.Pending.Sub(coin.Amount) }); err != nil {
				return err
			}
			emit(ctx, types.EventLegSettled, h.Account, "sequence", sequence, "leg", l.name, "amount", coin.String())
			return l.pay(ctx, coin)
		})
		if err != nil {
			*l.leg = old
			k.log(ctx, "a harvest leg stays pending", "account", h.Account, "sequence", h.Sequence, "leg", l.name, "error", err)
			emit(ctx, types.EventLegPending, h.Account, "sequence", sequence, "leg", l.name, "amount", coin.String())
		}
	}
	return h, k.Harvests.Set(ctx, key, h)
}

// LegID names the incentive leg of a harvest for the module that receives it.
func LegID(account string, sequence uint64) string {
	return types.ModuleName + "/" + account + "/" + strconv.FormatUint(sequence, 10)
}

func (k *Keeper) payIncentive(ctx sdk.Context, h types.Harvest, terms types.Terms, coin sdk.Coin) error {
	if k.incentives == nil {
		return errorsmod.Wrap(pledgeway.ErrNotAllowed, "no incentive module is connected")
	}
	c := custodyOf(k, h.Account)
	moved, err := c.moved(ctx, []string{coin.Denom}, func() error {
		return k.incentives.ReceiveHarvest(ctx, c.address, terms.IncentiveProgram, LegID(h.Account, h.Sequence), coin)
	})
	if err != nil {
		return err
	}
	if !moved[0].Neg().Equal(coin.Amount) {
		return mismatch("the incentive leg", moved[0].Neg(), coin)
	}
	return nil
}

// SettleHarvest tries the pending legs of a harvest again. A settled harvest
// is returned as it is.
func (k *Keeper) SettleHarvest(ctx sdk.Context, msg *types.MsgSettleHarvest) (types.Harvest, error) {
	if _, err := pledgeway.Address("signer", msg.Signer); err != nil {
		return types.Harvest{}, err
	}
	h, err := k.Harvests.Get(ctx, collections.Join(msg.Account, msg.Sequence))
	if err != nil {
		return h, notFound(err, "harvest", msg.Account+" "+strconv.FormatUint(msg.Sequence, 10))
	}
	err = atomic(ctx, func(ctx sdk.Context) (err error) {
		h, err = k.settle(ctx, h)
		return err
	})
	return h, err
}
