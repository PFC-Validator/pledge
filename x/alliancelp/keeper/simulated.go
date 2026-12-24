package keeper

import (
	"context"
	"errors"
	"math/big"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/alliancelp/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

// SimulatedBank also mints and burns the shares of the test pools.
type SimulatedBank interface {
	expected.Bank
	MintCoins(ctx context.Context, module string, amt sdk.Coins) error
	BurnCoins(ctx context.Context, module string, amt sdk.Coins) error
}

// simulatedVenue is a constant-product pool inside this module. It stands in
// for a real market in local tests and says so in every answer.
type simulatedVenue struct {
	k    *Keeper
	bank SimulatedBank
}

var _ expected.LiquidityVenue = (*simulatedVenue)(nil)

// EnableSimulatedVenue adds the built-in test pools. A chain with real funds
// must not call it.
func (k *Keeper) EnableSimulatedVenue(bank SimulatedBank) {
	k.simulated = &simulatedVenue{k: k, bank: bank}
	k.RegisterVenueKind(types.SimulatedKind, k.simulated)
}

func (k *Keeper) simulatedPools() (*simulatedVenue, error) {
	if k.simulated == nil {
		return nil, errorsmod.Wrap(pledgeway.ErrNotAllowed, "this chain has no simulated pools")
	}
	return k.simulated, nil
}

func (s *simulatedVenue) get(ctx sdk.Context, id string) (types.SimulatedPool, error) {
	p, err := s.k.SimulatedPools.Get(ctx, id)
	return p, notFound(err, "simulated pool", id)
}

// usable returns a pool that is not halted, or only an active one.
func (s *simulatedVenue) usable(ctx sdk.Context, id string, exit bool) (types.SimulatedPool, error) {
	p, err := s.get(ctx, id)
	if err != nil {
		return p, err
	}
	if p.State == types.SimulatedPoolState_SIMULATED_POOL_STATE_ACTIVE ||
		exit && p.State == types.SimulatedPoolState_SIMULATED_POOL_STATE_EXIT_ONLY {
		return p, nil
	}
	return p, errorsmod.Wrapf(pledgeway.ErrHeld, "simulated pool %s is %s", id, p.State)
}

func claimable(p types.SimulatedPool) bool { return p.FeeMode == types.FeeMode_FEE_MODE_CLAIMABLE }

func (s *simulatedVenue) Pool(ctx sdk.Context, id string) (types.Pool, error) {
	p, err := s.get(ctx, id)
	if err != nil {
		return types.Pool{}, err
	}
	out := types.Pool{
		Address: types.SimulatedPoolAddress(id), FeeMode: p.FeeMode, Simulated: true,
		Open:     p.State == types.SimulatedPoolState_SIMULATED_POOL_STATE_ACTIVE,
		Reserves: [2]sdk.Coin{{Denom: p.DenomA, Amount: p.ReserveA}, {Denom: p.DenomB, Amount: p.ReserveB}},
		Shares:   p.Shares, FeeIndex: p.FeeIndex,
	}
	if !claimable(p) {
		out.ShareDenom = types.SimulatedShareDenom(id)
	}
	return out, nil
}

func ratio(a, b, c sdkmath.Int) sdkmath.Int {
	v := new(big.Int).Mul(a.BigInt(), b.BigInt())
	return sdkmath.NewIntFromBigInt(v.Quo(v, c.BigInt()))
}

// ratioUp is a*b/c rounded up, for a positive a*b.
func ratioUp(a, b, c sdkmath.Int) sdkmath.Int {
	v := new(big.Int).Mul(a.BigInt(), b.BigInt())
	v.Add(v, new(big.Int).Sub(c.BigInt(), big.NewInt(1)))
	return sdkmath.NewIntFromBigInt(v.Quo(v, c.BigInt()))
}

// sharesFor is what the amounts are worth, rounded down.
func sharesFor(p types.SimulatedPool, a, b sdkmath.Int) sdkmath.Int {
	if p.Shares.IsZero() {
		v := new(big.Int).Mul(a.BigInt(), b.BigInt())
		return sdkmath.NewIntFromBigInt(v.Sqrt(v))
	}
	return sdkmath.MinInt(ratio(a, p.Shares, p.ReserveA), ratio(b, p.Shares, p.ReserveB))
}

func (s *simulatedVenue) Quote(ctx sdk.Context, id string, max sdk.Coins) (sdk.Coins, sdkmath.Int, error) {
	p, err := s.usable(ctx, id, false)
	if err != nil {
		return nil, sdkmath.Int{}, err
	}
	a, b := max.AmountOf(p.DenomA), max.AmountOf(p.DenomB)
	shares := sharesFor(p, a, b)
	if !shares.IsPositive() {
		return nil, shares, errorsmod.Wrapf(pledgeway.ErrInsufficient, "%s gives no share of simulated pool %s", max, id)
	}
	if p.Shares.IsPositive() {
		a, b = ratioUp(shares, p.ReserveA, p.Shares), ratioUp(shares, p.ReserveB, p.Shares)
	}
	return sdk.NewCoins(sdk.NewCoin(p.DenomA, a), sdk.NewCoin(p.DenomB, b)), shares, nil
}

func (s *simulatedVenue) Provide(ctx sdk.Context, holder sdk.AccAddress, id string, used sdk.Coins) (sdkmath.Int, error) {
	p, err := s.usable(ctx, id, false)
	if err != nil {
		return sdkmath.Int{}, err
	}
	a, b := used.AmountOf(p.DenomA), used.AmountOf(p.DenomB)
	shares := sharesFor(p, a, b)
	if !shares.IsPositive() || len(used) != 2 {
		return shares, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "%s gives no share of simulated pool %s", used, id)
	}
	if err := s.move(ctx, p, holder, shares); err != nil {
		return shares, err
	}
	p.ReserveA, p.ReserveB, p.Shares = p.ReserveA.Add(a), p.ReserveB.Add(b), p.Shares.Add(shares)
	if p.Shares.GT(types.MaxAmount) || p.ReserveA.GT(types.MaxAmount) || p.ReserveB.GT(types.MaxAmount) {
		return shares, errorsmod.Wrapf(pledgeway.ErrLimit, "simulated pool %s is full", id)
	}
	if err := s.k.SimulatedPools.Set(ctx, id, p); err != nil {
		return shares, err
	}
	if err := s.bank.SendCoins(ctx, holder, types.SimulatedPoolAddress(id), used); err != nil {
		return shares, err
	}
	emit(ctx, types.EventSimulatedChanged, id, "holder", holder.String(), "added", used.String(), "shares", shares.String())
	return shares, nil
}

func (s *simulatedVenue) Withdraw(ctx sdk.Context, holder sdk.AccAddress, id string, shares sdkmath.Int) error {
	p, err := s.usable(ctx, id, true)
	if err != nil {
		return err
	}
	if err := types.ValidateAmount(shares); err != nil {
		return err
	}
	if shares.GT(p.Shares) {
		return errorsmod.Wrapf(pledgeway.ErrInsufficient, "simulated pool %s has %s shares", id, p.Shares)
	}
	if err := s.move(ctx, p, holder, shares.Neg()); err != nil {
		return err
	}
	a, b := ratio(shares, p.ReserveA, p.Shares), ratio(shares, p.ReserveB, p.Shares)
	p.ReserveA, p.ReserveB, p.Shares = p.ReserveA.Sub(a), p.ReserveB.Sub(b), p.Shares.Sub(shares)
	if err := s.k.SimulatedPools.Set(ctx, id, p); err != nil {
		return err
	}
	out := sdk.NewCoins(sdk.NewCoin(p.DenomA, a), sdk.NewCoin(p.DenomB, b))
	emit(ctx, types.EventSimulatedChanged, id, "holder", holder.String(), "removed", out.String(), "shares", shares.String())
	if out.Empty() {
		return nil
	}
	return s.bank.SendCoins(ctx, types.SimulatedPoolAddress(id), holder, out)
}

// move adds shares to a holder, or takes them.
func (s *simulatedVenue) move(ctx sdk.Context, p types.SimulatedPool, holder sdk.AccAddress, shares sdkmath.Int) error {
	if claimable(p) {
		h, err := s.holder(ctx, p, holder)
		if err != nil {
			return err
		}
		h.Shares = h.Shares.Add(shares)
		if h.Shares.IsNegative() {
			return errorsmod.Wrapf(pledgeway.ErrInsufficient, "%s does not have that many shares of simulated pool %s", holder, p.Id)
		}
		return s.setHolder(ctx, h)
	}
	coins := sdk.NewCoins(sdk.NewCoin(types.SimulatedShareDenom(p.Id), shares.Abs()))
	if shares.IsPositive() {
		if err := s.bank.MintCoins(ctx, types.SimulatedAccount, coins); err != nil {
			return err
		}
		return s.bank.SendCoinsFromModuleToAccount(ctx, types.SimulatedAccount, holder, coins)
	}
	if err := s.bank.SendCoinsFromAccountToModule(ctx, holder, types.SimulatedAccount, coins); err != nil {
		return err
	}
	return s.bank.BurnCoins(ctx, types.SimulatedAccount, coins)
}

// holder returns a holder with the fees credited up to now.
func (s *simulatedVenue) holder(ctx sdk.Context, p types.SimulatedPool, holder sdk.AccAddress) (types.SimulatedHolder, error) {
	zero := sdkmath.ZeroInt()
	h, err := s.k.SimulatedHolders.Get(ctx, collections.Join(p.Id, holder.String()))
	if errors.Is(err, collections.ErrNotFound) {
		h, err = types.SimulatedHolder{Pool: p.Id, Holder: holder.String(), Shares: zero, CreditA: zero, CreditB: zero, ClaimIndexA: p.ClaimIndexA, ClaimIndexB: p.ClaimIndexB}, nil
	}
	if err != nil {
		return h, err
	}
	h.CreditA = h.CreditA.Add(h.Shares.Mul(p.ClaimIndexA.Sub(h.ClaimIndexA)))
	h.CreditB = h.CreditB.Add(h.Shares.Mul(p.ClaimIndexB.Sub(h.ClaimIndexB)))
	h.ClaimIndexA, h.ClaimIndexB = p.ClaimIndexA, p.ClaimIndexB
	return h, nil
}

func (s *simulatedVenue) setHolder(ctx sdk.Context, h types.SimulatedHolder) error {
	return s.k.SimulatedHolders.Set(ctx, collections.Join(h.Pool, h.Holder), h)
}

var scale = sdkmath.NewIntFromBigInt(types.Scale)

func (s *simulatedVenue) Swap(ctx sdk.Context, trader sdk.AccAddress, id string, in sdk.Coin, minOut sdkmath.Int) error {
	_, err := s.swap(ctx, trader, id, in, minOut)
	return err
}

func (s *simulatedVenue) swap(ctx sdk.Context, trader sdk.AccAddress, id string, in sdk.Coin, minOut sdkmath.Int) (sdk.Coin, error) {
	p, err := s.usable(ctx, id, false)
	if err != nil {
		return sdk.Coin{}, err
	}
	if err := types.ValidateCoin(in); err != nil {
		return sdk.Coin{}, err
	}
	if minOut.IsNil() || !p.Shares.IsPositive() || in.Denom != p.DenomA && in.Denom != p.DenomB {
		return sdk.Coin{}, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "simulated pool %s cannot sell %s", id, in)
	}
	// The pool as the trader sees it, which side comes in first.
	inReserve, outReserve, inIndex, unclaimed, outDenom := &p.ReserveA, &p.ReserveB, &p.ClaimIndexA, &p.UnclaimedA, p.DenomB
	if in.Denom == p.DenomB {
		inReserve, outReserve, inIndex, unclaimed, outDenom = &p.ReserveB, &p.ReserveA, &p.ClaimIndexB, &p.UnclaimedB, p.DenomA
	}
	before := types.Invariant(p.ReserveA, p.ReserveB)
	net := in.Amount.MulRaw(int64(types.BasisPoints - p.FeeBps)).QuoRaw(types.BasisPoints)
	fee := in.Amount.Sub(net)
	out := sdk.Coin{Denom: outDenom, Amount: ratio(*outReserve, net, inReserve.Add(net))}
	if !out.Amount.IsPositive() || out.Amount.LT(minOut) {
		return out, errorsmod.Wrapf(pledgeway.ErrInsufficient, "simulated pool %s gives %s, less than %s", id, out, minOut)
	}
	*outReserve = outReserve.Sub(out.Amount)
	if claimable(p) {
		*inReserve, *unclaimed = inReserve.Add(net), unclaimed.Add(fee)
		*inIndex = inIndex.Add(ratio(fee, scale, p.Shares))
	} else {
		*inReserve = inReserve.Add(in.Amount)
	}
	if inReserve.GT(types.MaxAmount) {
		return out, errorsmod.Wrapf(pledgeway.ErrLimit, "simulated pool %s is full", id)
	}
	if p.FeeMode == types.FeeMode_FEE_MODE_EMBEDDED {
		// Rounded down from both sides, so that the record never claims more
		// growth than there was.
		growth := types.Invariant(p.ReserveA, p.ReserveB)
		growth.Sub(growth, before.Add(before, big.NewInt(1)))
		if growth.Sign() > 0 {
			p.FeeIndex = p.FeeIndex.Add(sdkmath.NewIntFromBigInt(growth.Quo(growth, p.Shares.BigInt())))
		}
	}
	if err := s.k.SimulatedPools.Set(ctx, id, p); err != nil {
		return out, err
	}
	pool := types.SimulatedPoolAddress(id)
	if err := s.bank.SendCoins(ctx, trader, pool, sdk.NewCoins(in)); err != nil {
		return out, err
	}
	emit(ctx, types.EventSimulatedTrade, id, "trader", trader.String(), "input", in.String(), "output", out.String())
	return out, s.bank.SendCoins(ctx, pool, trader, sdk.NewCoins(out))
}

func (s *simulatedVenue) Claim(ctx sdk.Context, holder sdk.AccAddress, id string) error {
	p, err := s.usable(ctx, id, true)
	if err != nil || !claimable(p) {
		return err
	}
	h, err := s.holder(ctx, p, holder)
	if err != nil {
		return err
	}
	a, b := h.CreditA.Quo(scale), h.CreditB.Quo(scale)
	h.CreditA, h.CreditB = h.CreditA.Sub(a.Mul(scale)), h.CreditB.Sub(b.Mul(scale))
	p.UnclaimedA, p.UnclaimedB = p.UnclaimedA.Sub(a), p.UnclaimedB.Sub(b)
	if err := s.setHolder(ctx, h); err != nil {
		return err
	}
	if err := s.k.SimulatedPools.Set(ctx, id, p); err != nil {
		return err
	}
	out := sdk.NewCoins(sdk.NewCoin(p.DenomA, a), sdk.NewCoin(p.DenomB, b))
	if out.Empty() {
		return nil
	}
	return s.bank.SendCoins(ctx, types.SimulatedPoolAddress(id), holder, out)
}

func (s *simulatedVenue) Shares(ctx sdk.Context, holder sdk.AccAddress, id string) (sdkmath.Int, error) {
	p, err := s.get(ctx, id)
	if err != nil {
		return sdkmath.Int{}, err
	}
	if !claimable(p) {
		return s.bank.GetBalance(ctx, holder, types.SimulatedShareDenom(id)).Amount, nil
	}
	h, err := s.holder(ctx, p, holder)
	return h.Shares, err
}
