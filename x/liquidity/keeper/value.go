package keeper

import (
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	lptypes "github.com/terra-money/core/v2/x/alliancelp/types"
	"github.com/terra-money/core/v2/x/liquidity/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	policytypes "github.com/terra-money/core/v2/x/policy/types"
	oracletypes "github.com/terra-money/core/v2/x/priceoracle/types"
)

// marks reads the price of every asset at this height. One that is missing
// blocks every decision, because the weights depend on the whole.
func (k *Keeper) marks(ctx sdk.Context, m types.Mandate) (map[string]types.Mark, bool, error) {
	real := false
	for _, id := range m.Config.Venues() {
		v, err := k.book.GetVenue(ctx, id)
		if err != nil {
			return nil, false, err
		}
		real = real || !v.Simulated
	}
	out, simulated := make(map[string]types.Mark), !real
	for _, a := range m.Config.Assets {
		if a.Feed == "" {
			out[a.Denom] = types.NewMark(a, sdkmath.OneInt(), 0, m.Config.UnitExponent)
			continue
		}
		p, s, err := k.prices.Price(ctx, a.Feed)
		if err != nil {
			return nil, false, err
		}
		if s != oracletypes.PriceState_PRICE_STATE_FRESH {
			return nil, false, errorsmod.Wrapf(pledgeway.ErrHeld, "the price of %s is %s", a.Denom, s)
		}
		if p.Base != a.Base || p.Quote != m.Config.Unit || p.Decimals > maxDecimals || lptypes.ValidateAmount(p.Value) != nil {
			return nil, false, errorsmod.Wrapf(pledgeway.ErrHeld, "feed %s is not the price of %s in %s", a.Feed, a.Base, m.Config.Unit)
		}
		if real && (p.Simulated || p.Shadow) {
			return nil, false, errorsmod.Wrapf(pledgeway.ErrHeld, "feed %s is not for real money", a.Feed)
		}
		simulated = simulated || p.Simulated
		out[a.Denom] = types.NewMark(a, p.Value, p.Decimals, m.Config.UnitExponent)
	}
	return out, simulated, nil
}

// maxDecimals bounds the arithmetic whatever a feed says.
const maxDecimals = 36

// holding is one position at a height.
type holding struct {
	pool   lptypes.Pool
	shares sdkmath.Int
	value  sdkmath.Int
}

// portfolio is a mandate's account at one height and at one set of prices.
type portfolio struct {
	marks     map[string]types.Mark
	simulated bool
	idle      map[string]sdkmath.Int
	idleValue sdkmath.Int
	positions []holding
	total     sdkmath.Int
}

func (p portfolio) value(c sdk.Coin) sdkmath.Int { return p.marks[c.Denom].Value(c.Amount) }

func (p portfolio) values(coins sdk.Coins) sdkmath.Int {
	total := sdkmath.ZeroInt()
	for _, c := range coins {
		total = total.Add(p.value(c))
	}
	return total
}

// fair is what a pool is worth at the oracle's prices.
func (p portfolio) fair(pool lptypes.Pool) sdkmath.Int {
	return types.FairValue(p.value(pool.Reserves[0]), p.value(pool.Reserves[1]))
}

func (p portfolio) divergence(pool lptypes.Pool) sdkmath.Int {
	return types.Divergence(p.value(pool.Reserves[0]), p.value(pool.Reserves[1]))
}

// valuation looks through every position once. Pending fees and transfers that
// the book did not record are not part of it.
func (k *Keeper) valuation(ctx sdk.Context, m types.Mandate) (portfolio, error) {
	marks, simulated, err := k.marks(ctx, m)
	if err != nil {
		return portfolio{}, err
	}
	p := portfolio{marks: marks, simulated: simulated, idle: make(map[string]sdkmath.Int), idleValue: sdkmath.ZeroInt()}
	for _, a := range m.Config.Assets {
		b, err := k.book.GetBalance(ctx, m.Id, a.Denom)
		if err != nil {
			return p, err
		}
		p.idle[a.Denom] = b.Idle
		p.idleValue = p.idleValue.Add(marks[a.Denom].Value(b.Idle))
	}
	p.total = p.idleValue
	for _, band := range m.Config.Positions {
		pos, err := k.book.GetPosition(ctx, m.Id, band.Venue)
		if err != nil {
			return p, err
		}
		h := holding{shares: pos.Shares, value: sdkmath.ZeroInt()}
		if h.pool, err = k.book.GetPool(ctx, band.Venue); err != nil {
			return p, err
		}
		if h.shares.IsPositive() {
			h.value = types.Part(p.fair(h.pool), h.shares, h.pool.Shares)
		}
		p.positions = append(p.positions, h)
		p.total = p.total.Add(h.value)
	}
	if p.total.GT(types.MaxValue) {
		return p, errorsmod.Wrapf(pledgeway.ErrLimit, "%s is worth too much to count in 10^-%d %s", m.Id, m.Config.UnitExponent, m.Config.Unit)
	}
	return p, nil
}

// composition is what the account holds, in coins.
func (k *Keeper) composition(ctx sdk.Context, m types.Mandate) (types.Closing, error) {
	c := types.Closing{Epoch: m.Epoch.Number}
	for _, a := range m.Config.Assets {
		b, err := k.book.GetBalance(ctx, m.Id, a.Denom)
		if err != nil {
			return c, err
		}
		c.Holdings = c.Holdings.Add(sdk.NewCoin(a.Denom, b.Idle))
		c.Funded = c.Funded.Add(sdk.NewCoin(a.Denom, b.Funded))
		c.Returned = c.Returned.Add(sdk.NewCoin(a.Denom, b.Returned))
	}
	for _, band := range m.Config.Positions {
		pos, err := k.book.GetPosition(ctx, m.Id, band.Venue)
		if err != nil {
			return c, err
		}
		if !pos.Shares.IsPositive() {
			continue
		}
		pool, err := k.book.GetPool(ctx, band.Venue)
		if err != nil {
			return c, err
		}
		c.Holdings = c.Holdings.Add(pool.Part(pos.Shares)...)
	}
	return c, nil
}

// held is what the account would be worth if nothing had been moved since the
// last closing. It can fall below zero when more was returned than was there.
func (k *Keeper) held(ctx sdk.Context, m types.Mandate, p portfolio) (sdkmath.Int, error) {
	total := sdkmath.ZeroInt()
	for _, a := range m.Config.Assets {
		b, err := k.book.GetBalance(ctx, m.Id, a.Denom)
		if err != nil {
			return total, err
		}
		amount := m.Closing.Holdings.AmountOf(a.Denom).
			Add(b.Funded).Sub(m.Closing.Funded.AmountOf(a.Denom)).
			Sub(b.Returned).Add(m.Closing.Returned.AmountOf(a.Denom))
		total = total.Add(p.marks[a.Denom].Value(amount))
	}
	return total, nil
}

// rebalancing is an action within the account, whose funds stay in custody.
func rebalancing(m types.Mandate, scope, unit string, value sdkmath.Int, operation string) policytypes.Action {
	return policytypes.Action{
		Scope: scope, Action: expected.ActionRebalance, Principal: m.Config.Strategist, Signer: m.Config.Strategist,
		Denom: unit, Amount: value, Recipient: lptypes.CustodyAddress(m.Id).String(), Operation: operation,
	}
}

// limit asks x/policy whether a value is within one of the limits that are not
// amounts of a coin.
func (k *Keeper) limit(ctx sdk.Context, m types.Mandate, scope, unit string, value sdkmath.Int) error {
	return expected.CompareLiquidityLimit(ctx, k.policy, rebalancing(m, scope, unit, value, ""))
}

// fits asks whether a budget covers a coin now, without using it.
func (k *Keeper) fits(ctx sdk.Context, m types.Mandate, scope, action, venue string, c sdk.Coin) error {
	v, err := k.book.GetVenue(ctx, venue)
	if err != nil {
		return err
	}
	return expected.CompareLiquidityLimit(ctx, k.policy, policytypes.Action{
		Scope: scope, Action: action, Principal: m.Config.Strategist, Signer: m.Config.Strategist, Denom: c.Denom, Amount: c.Amount, Recipient: v.Address,
	})
}

// largest returns the largest value up to max that ok accepts, and the last
// refusal. ok must accept whatever is less than something it accepts.
func largest(max sdkmath.Int, ok func(sdkmath.Int) error) (sdkmath.Int, error) {
	low, high := sdkmath.ZeroInt(), max
	var refusal error
	for try := max; low.LT(high); {
		if err := ok(try); err != nil {
			refusal, high = err, try.SubRaw(1)
		} else {
			low = try
		}
		// The middle, rounded up.
		try = low.Add(high).AddRaw(1).QuoRaw(2)
	}
	return low, refusal
}
