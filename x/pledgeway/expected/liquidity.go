package expected

import (
	"context"
	"slices"

	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	alliancelp "github.com/terra-money/core/v2/x/alliancelp/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	policy "github.com/terra-money/core/v2/x/policy/types"
)

// Actions of the liquidity modules in x/policy.
const (
	// ActionProvide puts coins into a pool. The position's own scope decides,
	// and its budgets cap what is in the pool, because the capacity comes back
	// when the liquidity does.
	ActionProvide = "liquidity.provide"
	// ActionConvert sells one coin for another, in the account's scope.
	ActionConvert = "liquidity.convert"
	// ActionRebalance covers the limits that are not amounts of a coin.
	ActionRebalance = "liquidity.rebalance"
)

// Limits that are not amounts of a coin are x/policy budgets in these units,
// so that they tighten at once and loosen only through the recovery quorum
// and its delay, like every other limit. No coin has such a denom.
const (
	// LimitSlippage and LimitDivergence are the highest allowed values, in
	// basis points. Only LimitCost is used up. The others are compared.
	LimitSlippage   = "limit/slippage_bps"
	LimitDivergence = "limit/divergence_bps"
	// LimitWeight is the highest share of the managed value that a position
	// may reach, in basis points. It belongs in the position's scope.
	LimitWeight = "limit/weight_bps"
	// LimitTurnover is the highest share of the value that an epoch may move,
	// in basis points, and LimitTrade the highest value of one move, in the
	// account's unit.
	LimitTurnover = "limit/turnover_bps"
	LimitTrade    = "limit/trade"
	// LimitCost is used up by the value lost in trading, in the account's unit,
	// and refills as the budget says.
	LimitCost = "limit/cost"
)

// AuthorizeLiquidity checks an action and charges it, or holds its capacity
// until ReleaseBudget when reserve is set. The principal needs a grant in the
// action's own scope, and one of the scopes that apply needs a budget for the
// denom: a limit that nobody set allows nothing.
func AuthorizeLiquidity(ctx sdk.Context, p Policy, a policy.Action, reserve bool) error {
	if err := limited(ctx, p, a); err != nil {
		return err
	}
	decide := p.Authorize
	if reserve {
		decide = p.ReserveBudget
	}
	d, err := decide(ctx, a)
	return granted(a, d, err)
}

// CompareLiquidityLimit checks a value against a limit without using it up. A
// value of zero is within every limit, but the grant and the limit must exist.
func CompareLiquidityLimit(ctx sdk.Context, p Policy, a policy.Action) error {
	if err := limited(ctx, p, a); err != nil {
		return err
	}
	a.Amount = sdkmath.MaxInt(a.Amount, sdkmath.OneInt())
	d, err := p.Evaluate(ctx, a)
	if err == nil {
		err = d.Err()
	}
	return granted(a, d, err)
}

func granted(a policy.Action, d policy.Decision, err error) error {
	if err == nil && !d.Granted {
		return errorsmod.Wrapf(pledgeway.ErrDenied, "%s has no grant for %s in %s", a.Principal, a.Action, a.Scope)
	}
	return err
}

// limited asks about the largest amount there is. No budget covers it.
func limited(ctx sdk.Context, p Policy, a policy.Action) error {
	a.Amount, a.Operation = alliancelp.MaxAmount, ""
	d, err := p.Evaluate(ctx, a)
	if err == nil && !slices.Contains(d.Reasons, policy.ReasonBudgetExhausted) {
		return errorsmod.Wrapf(pledgeway.ErrDenied, "no policy limits %s of %s in %s", a.Action, a.Denom, a.Scope)
	}
	return err
}

// LiquidityVenue reaches one kind of two-asset pool. The caller measures every
// balance itself and does not rely on what an adapter reports. holder is the
// account whose coins and shares move. A failed call leaves writes that the
// caller has to discard.
type LiquidityVenue interface {
	// Pool describes a pool as it is now.
	Pool(ctx sdk.Context, pool string) (alliancelp.Pool, error)
	// Quote returns what Provide would take from max and the shares it would
	// give. Provide takes exactly the used amounts of a quote.
	Quote(ctx sdk.Context, pool string, max sdk.Coins) (used sdk.Coins, shares sdkmath.Int, err error)
	Provide(ctx sdk.Context, holder sdk.AccAddress, pool string, used sdk.Coins) (shares sdkmath.Int, err error)
	// Withdraw burns shares for a proportional part of both reserves.
	Withdraw(ctx sdk.Context, holder sdk.AccAddress, pool string, shares sdkmath.Int) error
	Swap(ctx sdk.Context, trader sdk.AccAddress, pool string, in sdk.Coin, minOut sdkmath.Int) error
	// Claim pays out the holder's claimable fees.
	Claim(ctx sdk.Context, holder sdk.AccAddress, pool string) error
	// Shares is what the holder has.
	Shares(ctx sdk.Context, holder sdk.AccAddress, pool string) (sdkmath.Int, error)
}

// CommunityPool is the part of x/distribution that the liquidity modules use.
type CommunityPool interface {
	FundCommunityPool(ctx context.Context, amount sdk.Coins, sender sdk.AccAddress) error
	DistributeFromFeePool(ctx context.Context, amount sdk.Coins, to sdk.AccAddress) error
}

// IncentiveFunder is x/incentives, for a harvest's incentive leg.
type IncentiveFunder interface {
	// ReceiveHarvest takes the amount from an address into a program's budget.
	// leg is unique across the chain and works once.
	ReceiveHarvest(ctx sdk.Context, from sdk.AccAddress, program, leg string, amount sdk.Coin) error
}

// LiquidityCustody tells which addresses hold treasury liquidity. They may not
// earn incentives.
type LiquidityCustody interface {
	IsCustody(ctx sdk.Context, address string) (bool, error)
}

// LiquidityBook is x/alliancelp, for the manager. Whoever holds it can deploy
// an account's funds within x/policy, so the application gives it to the
// manager only.
type LiquidityBook interface {
	OpenAccount(ctx sdk.Context, account alliancelp.Account, terms alliancelp.Terms) error
	SetAdmin(ctx sdk.Context, account, admin string) error
	// SetTerms changes what happens to money from now on. Lots and harvests
	// keep the terms they were made under.
	SetTerms(ctx sdk.Context, account string, terms alliancelp.Terms) error
	// OpenPosition lets an account use a venue. It claims the position's
	// policy scope for the account's owner. Opening it again changes nothing.
	OpenPosition(ctx sdk.Context, account, venue string) (alliancelp.Position, error)

	GetAccount(ctx sdk.Context, id string) (alliancelp.Account, error)
	GetVenue(ctx sdk.Context, id string) (alliancelp.Venue, error)
	GetPool(ctx sdk.Context, venue string) (alliancelp.Pool, error)
	GetPosition(ctx sdk.Context, account, venue string) (alliancelp.Position, error)
	GetBalance(ctx sdk.Context, account, denom string) (alliancelp.Balance, error)

	// Provide deploys at most max from the idle balance. Convert sells idle
	// funds and returns what arrived. Both need a grant and a limit in x/policy.
	Provide(ctx sdk.Context, move LiquidityMove, max sdk.Coins) (alliancelp.Lot, error)
	Convert(ctx sdk.Context, move LiquidityMove, in sdk.Coin, denom string) (sdk.Coin, error)
	// Withdraw takes shares back in kind into the idle balance. Before that it
	// collects the fees of a venue that pays them on a claim. When that fails it
	// goes on, and the position's fees_owed asks for a Collect later.
	Withdraw(ctx sdk.Context, account, venue string, shares sdkmath.Int) (sdk.Coins, error)
	// Collect takes the fees that can be proven, splits them under the current
	// terms and pays each part, or leaves it pending.
	Collect(ctx sdk.Context, account, venue string) ([]alliancelp.Harvest, error)
}

// LiquidityMove says who does what where.
type LiquidityMove struct {
	Account string
	Venue   string
	// Operation is unique for the account.
	Operation string
	// Principal is whose authority moves the funds, and Signer who signed for
	// it.
	Principal string
	Signer    string
}
