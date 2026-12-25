package keeper

import (
	"slices"
	"strconv"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/alliancelp/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// RegisterVenue approves a pool with the terms its adapter reports.
func (k *Keeper) RegisterVenue(ctx sdk.Context, msg *types.MsgRegisterVenue) (types.Venue, error) {
	var v types.Venue
	adapter, ok := k.venues[msg.Kind]
	if !ok {
		return v, errorsmod.Wrapf(pledgeway.ErrNotAllowed, "venue kind %.80q is not enabled", msg.Kind)
	}
	if taken, err := k.Venues.Has(ctx, msg.Id); err != nil {
		return v, err
	} else if taken {
		return v, errorsmod.Wrapf(pledgeway.ErrConflict, "venue %s", msg.Id)
	}
	p, err := adapter.Pool(ctx, msg.Pool)
	if err != nil {
		return v, err
	}
	v = types.Venue{
		Id: msg.Id, Kind: msg.Kind, Pool: msg.Pool, Denoms: []string{p.Reserves[0].Denom, p.Reserves[1].Denom},
		Address: p.Address.String(), ShareDenom: p.ShareDenom, FeeMode: p.FeeMode, Simulated: p.Simulated,
		State: types.VenueState_VENUE_STATE_ACTIVE, RegisteredHeight: ctx.BlockHeight(),
	}
	if err := v.Validate(); err != nil {
		return v, err
	}
	emit(ctx, types.EventVenueRegistered, v.Id, "kind", v.Kind, "simulated", strconv.FormatBool(v.Simulated))
	return v, k.Venues.Set(ctx, v.Id, v)
}

// RetireVenue stops new exposure to a venue.
func (k *Keeper) RetireVenue(ctx sdk.Context, id string) error {
	v, err := k.GetVenue(ctx, id)
	if err != nil {
		return err
	}
	if v.State == types.VenueState_VENUE_STATE_RETIRED {
		return errorsmod.Wrapf(pledgeway.ErrState, "venue %s is already retired", id)
	}
	v.State = types.VenueState_VENUE_STATE_RETIRED
	emit(ctx, types.EventVenueRetired, id)
	return k.Venues.Set(ctx, id, v)
}

// OpenAccount opens an empty account in a namespace the owner owns.
func (k *Keeper) OpenAccount(ctx sdk.Context, a types.Account, terms types.Terms) error {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	if err := a.Validate(params.MaxFunders); err != nil {
		return err
	}
	if err := k.checkTerms(terms); err != nil {
		return err
	}
	owner, err := k.policy.NamespaceOwner(ctx, pledgeway.Namespace(a.Id))
	if err != nil {
		return err
	}
	if owner.String() != a.Owner {
		return unauthorized("%s does not own namespace %s", a.Owner, pledgeway.Namespace(a.Id))
	}
	if taken, err := k.Accounts.Has(ctx, a.Id); err != nil {
		return err
	} else if taken {
		return errorsmod.Wrapf(pledgeway.ErrConflict, "liquidity account %s", a.Id)
	}
	a.Custody = types.CustodyAddress(a.Id).String()
	a.State, a.CreatedHeight = types.AccountState_ACCOUNT_STATE_OPEN, ctx.BlockHeight()
	a.TermsVersion, a.NextHarvest = 0, 1
	return atomic(ctx, func(ctx sdk.Context) error {
		if err := k.policy.ClaimScope(ctx, a.Id, owner); err != nil {
			return err
		}
		if err := k.Custodies.Set(ctx, a.Custody, a.Id); err != nil {
			return err
		}
		emit(ctx, types.EventAccountOpened, a.Id, "owner", a.Owner, "admin", a.Admin, "custody", a.Custody)
		return k.addTerms(ctx, a, terms)
	})
}

// checkTerms refuses a destination that the bank would refuse, because the
// funds could then never come back.
func (k *Keeper) checkTerms(t types.Terms) error {
	if err := t.Validate(); err != nil || t.ReturnTo == "" {
		return err
	}
	if k.bank.BlockedAddr(sdk.MustAccAddressFromBech32(t.ReturnTo)) {
		return errorsmod.Wrapf(sdkerrors.ErrUnauthorized, "%s is not allowed to receive funds", t.ReturnTo)
	}
	return nil
}

// addTerms stores the next version and the account that uses it.
func (k *Keeper) addTerms(ctx sdk.Context, a types.Account, t types.Terms) error {
	if a.TermsVersion >= types.MaxTermsVersions {
		return errorsmod.Wrapf(pledgeway.ErrLimit, "account %s has had %d versions of its terms", a.Id, a.TermsVersion)
	}
	a.TermsVersion++
	t.Version, t.Height = a.TermsVersion, ctx.BlockHeight()
	if err := k.Terms.Set(ctx, collections.Join(a.Id, t.Version), t); err != nil {
		return err
	}
	return k.Accounts.Set(ctx, a.Id, a)
}

// SetTerms changes the terms of later deposits and harvests.
func (k *Keeper) SetTerms(ctx sdk.Context, account string, t types.Terms) error {
	a, old, err := k.accountTerms(ctx, account)
	if err != nil || old.Same(t) {
		return err
	}
	if err := k.checkTerms(t); err != nil {
		return err
	}
	if a.State != types.AccountState_ACCOUNT_STATE_OPEN {
		return errorsmod.Wrapf(pledgeway.ErrState, "account %s is winding down", a.Id)
	}
	emit(ctx, types.EventAccountChanged, a.Id, "terms_version", strconv.FormatUint(a.TermsVersion+1, 10))
	return nested(ctx, func(ctx sdk.Context) error { return k.addTerms(ctx, a, t) })
}

func (k *Keeper) accountTerms(ctx sdk.Context, id string) (types.Account, types.Terms, error) {
	a, err := k.GetAccount(ctx, id)
	if err != nil {
		return a, types.Terms{}, err
	}
	t, err := k.Terms.Get(ctx, collections.Join(id, a.TermsVersion))
	return a, t, err
}

// SetAdmin replaces who may unwind.
func (k *Keeper) SetAdmin(ctx sdk.Context, account, admin string) error {
	a, err := k.GetAccount(ctx, account)
	if err != nil {
		return err
	}
	if _, err := pledgeway.Address("admin", admin); err != nil {
		return err
	}
	a.Admin = admin
	emit(ctx, types.EventAccountChanged, a.Id, "admin", admin)
	return k.Accounts.Set(ctx, a.Id, a)
}

// managed returns an account to someone who may take its liquidity back.
func (k *Keeper) managed(ctx sdk.Context, id, signer string) (types.Account, error) {
	a, err := k.GetAccount(ctx, id)
	if err != nil {
		return a, err
	}
	if signer != a.Owner && signer != a.Admin {
		return a, unauthorized("%s is neither the owner nor the admin of %s", signer, id)
	}
	return a, nil
}

// unwinding is managed, or anyone once the account is winding down.
func (k *Keeper) unwinding(ctx sdk.Context, id, signer string) (types.Account, error) {
	if _, err := pledgeway.Address("signer", signer); err != nil {
		return types.Account{}, err
	}
	a, err := k.GetAccount(ctx, id)
	if err != nil || a.State == types.AccountState_ACCOUNT_STATE_WINDING_DOWN {
		return a, err
	}
	return k.managed(ctx, id, signer)
}

// WindDown ends new exposure for good.
func (k *Keeper) WindDown(ctx sdk.Context, msg *types.MsgWindDown) error {
	a, err := k.managed(ctx, msg.Account, msg.Signer)
	if err != nil {
		return err
	}
	if a.State == types.AccountState_ACCOUNT_STATE_WINDING_DOWN {
		return errorsmod.Wrapf(pledgeway.ErrState, "account %s is already winding down", a.Id)
	}
	a.State = types.AccountState_ACCOUNT_STATE_WINDING_DOWN
	emit(ctx, types.EventAccountChanged, a.Id, "state", a.State.String())
	return k.Accounts.Set(ctx, a.Id, a)
}

// Fund moves coins into an account and records who paid them, or does neither.
func (k *Keeper) Fund(ctx sdk.Context, msg *types.MsgFund) (*types.MsgFundResponse, error) {
	funder, err := pledgeway.Address("funder", msg.Funder)
	if err != nil {
		return nil, err
	}
	if err := types.ValidateCoins(msg.Amount); err != nil {
		return nil, err
	}
	res := new(types.MsgFundResponse)
	err = atomic(ctx, func(ctx sdk.Context) error {
		return k.Operations.Once(ctx, msg.Funder, msg.OperationId, msg, res, func() error { return k.fund(ctx, funder, msg) })
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (k *Keeper) fund(ctx sdk.Context, funder sdk.AccAddress, msg *types.MsgFund) error {
	a, err := k.GetAccount(ctx, msg.Account)
	if err != nil {
		return err
	}
	switch {
	case msg.CommunityPool && msg.Funder != k.authority:
		return unauthorized("only governance can spend from the community pool")
	case !msg.CommunityPool && msg.Funder != a.Owner && !slices.Contains(a.Funders, msg.Funder):
		return unauthorized("%s is neither the owner nor a funder of %s", msg.Funder, a.Id)
	case a.State != types.AccountState_ACCOUNT_STATE_OPEN:
		return errorsmod.Wrapf(pledgeway.ErrState, "account %s is winding down", a.Id)
	}
	if err := k.bank.IsSendEnabledCoins(ctx, msg.Amount...); err != nil {
		return err
	}
	c := custodyOf(k, a.Id)
	denoms := denomsOf(msg.Amount)
	arrived, err := c.moved(ctx, denoms, func() error {
		if msg.CommunityPool {
			return k.pool.DistributeFromFeePool(ctx, msg.Amount, c.address)
		}
		return k.bank.SendCoins(ctx, funder, c.address, msg.Amount)
	})
	if err != nil {
		return err
	}
	for i, coin := range msg.Amount {
		if !arrived[i].Equal(coin.Amount) {
			return mismatch("funding", arrived[i].String()+coin.Denom, coin)
		}
		if err := k.change(ctx, a.Id, coin.Denom, func(b *types.Balance) {
			b.Idle, b.Funded = b.Idle.Add(coin.Amount), b.Funded.Add(coin.Amount)
		}); err != nil {
			return err
		}
	}
	key := collections.Join(a.Id, msg.OperationId)
	// Two funders can choose the same operation ID.
	if taken, err := k.Fundings.Has(ctx, key); err != nil {
		return err
	} else if taken {
		return errorsmod.Wrapf(pledgeway.ErrConflict, "funding %s of %s", msg.OperationId, a.Id)
	}
	emit(ctx, types.EventAccountFunded, a.Id, "operation_id", msg.OperationId, "funder", msg.Funder,
		"community_pool", strconv.FormatBool(msg.CommunityPool), "amount", msg.Amount.String())
	return k.Fundings.Set(ctx, key, types.Funding{
		Account: a.Id, OperationId: msg.OperationId, Funder: msg.Funder, CommunityPool: msg.CommunityPool,
		Amount: msg.Amount, Height: ctx.BlockHeight(),
	})
}

func denomsOf(coins sdk.Coins) []string {
	out := make([]string, len(coins))
	for i, c := range coins {
		out[i] = c.Denom
	}
	return out
}

// pay sends an amount out of an account's custody to where the terms say. The
// caller has already lowered the ledger, because a send hook can run code.
func (k *Keeper) pay(ctx sdk.Context, account string, t types.Terms, amount sdk.Coin) error {
	if err := k.bank.IsSendEnabledCoins(ctx, amount); err != nil {
		return err
	}
	c := custodyOf(k, account)
	left, err := c.moved(ctx, []string{amount.Denom}, func() error {
		if t.ReturnTo == "" {
			return k.pool.FundCommunityPool(ctx, sdk.NewCoins(amount), c.address)
		}
		to := sdk.MustAccAddressFromBech32(t.ReturnTo)
		if k.bank.BlockedAddr(to) {
			return errorsmod.Wrapf(sdkerrors.ErrUnauthorized, "%s is not allowed to receive funds", to)
		}
		before := k.bank.GetBalance(ctx, to, amount.Denom).Amount
		if err := k.bank.SendCoins(ctx, c.address, to, sdk.NewCoins(amount)); err != nil {
			return err
		}
		// A send restriction can redirect a transfer without an error.
		if arrived := k.bank.GetBalance(ctx, to, amount.Denom).Amount.Sub(before); arrived.LT(amount.Amount) {
			return mismatch("the payment", arrived, amount)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !left[0].Neg().Equal(amount.Amount) {
		return mismatch("the payment", left[0].Neg(), amount)
	}
	return nil
}

// returnIdle sends idle funds to where the current terms say.
func (k *Keeper) returnIdle(ctx sdk.Context, account string, coins sdk.Coins) error {
	_, terms, err := k.accountTerms(ctx, account)
	if err != nil {
		return err
	}
	for _, c := range coins {
		if err := k.change(ctx, account, c.Denom, func(b *types.Balance) {
			b.Idle, b.Returned = b.Idle.Sub(c.Amount), b.Returned.Add(c.Amount)
		}); err != nil {
			return err
		}
		if err := k.pay(ctx, account, terms, c); err != nil {
			return err
		}
		emit(ctx, types.EventReturned, account, "to", terms.ReturnTo, "amount", c.String())
	}
	return nil
}

// Return sends all idle funds of one denom back.
func (k *Keeper) Return(ctx sdk.Context, msg *types.MsgReturn) (sdkmath.Int, error) {
	a, err := k.unwinding(ctx, msg.Account, msg.Signer)
	if err != nil {
		return sdkmath.Int{}, err
	}
	b, err := k.GetBalance(ctx, a.Id, msg.Denom)
	if err != nil {
		return sdkmath.Int{}, err
	}
	if !b.Idle.IsPositive() {
		return sdkmath.Int{}, errorsmod.Wrapf(pledgeway.ErrInsufficient, "account %s has no idle %.80q", a.Id, msg.Denom)
	}
	return b.Idle, atomic(ctx, func(ctx sdk.Context) error {
		return k.returnIdle(ctx, a.Id, sdk.NewCoins(sdk.NewCoin(msg.Denom, b.Idle)))
	})
}

// unrecognized is what custody holds of a denom beyond the book.
func (k *Keeper) unrecognized(ctx sdk.Context, account, denom string) (sdkmath.Int, error) {
	b, err := k.GetBalance(ctx, account, denom)
	if err != nil {
		return sdkmath.Int{}, err
	}
	known := b.Idle.Add(b.Pending)
	positions, err := k.positionsOf(ctx, account)
	if err != nil {
		return sdkmath.Int{}, err
	}
	for _, p := range positions {
		v, err := k.GetVenue(ctx, p.Venue)
		if err != nil {
			return sdkmath.Int{}, err
		}
		if v.ShareDenom == denom {
			known = known.Add(p.Shares)
		}
	}
	return custodyOf(k, account).coins(ctx, denom)[0].Sub(known), nil
}

// SweepUnrecognized returns what arrived without a record.
func (k *Keeper) SweepUnrecognized(ctx sdk.Context, msg *types.MsgSweepUnrecognized) (sdkmath.Int, error) {
	a, err := k.managed(ctx, msg.Account, msg.Signer)
	if err != nil {
		return sdkmath.Int{}, err
	}
	if err := sdk.ValidateDenom(msg.Denom); err != nil {
		return sdkmath.Int{}, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, err.Error())
	}
	extra, err := k.unrecognized(ctx, a.Id, msg.Denom)
	if err != nil {
		return extra, err
	}
	if !extra.IsPositive() {
		return extra, errorsmod.Wrapf(pledgeway.ErrInsufficient, "account %s has no unrecognized %s", a.Id, msg.Denom)
	}
	_, terms, err := k.accountTerms(ctx, a.Id)
	if err != nil {
		return extra, err
	}
	return extra, atomic(ctx, func(ctx sdk.Context) error {
		coin := sdk.NewCoin(msg.Denom, extra)
		emit(ctx, types.EventReturned, a.Id, "to", terms.ReturnTo, "amount", coin.String(), "unrecognized", "true")
		return k.pay(ctx, a.Id, terms, coin)
	})
}
