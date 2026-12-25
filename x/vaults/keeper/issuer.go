package keeper

import (
	"errors"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	"github.com/terra-money/core/v2/x/vaults/types"
)

func (k *Keeper) issuer(ctx sdk.Context, id string) (types.Issuer, error) {
	i, err := k.Issuers.Get(ctx, id)
	return i, notFound(err, "issuer %.260q", id)
}

func (k *Keeper) minter(ctx sdk.Context, issuer, account string) (types.Minter, error) {
	m, err := k.Minters.Get(ctx, collections.Join(issuer, account))
	return m, notFound(err, "minter %.80q of issuer %s", account, issuer)
}

// CreateIssuer opens a new denom. The same request again changes nothing.
func (k *Keeper) CreateIssuer(ctx sdk.Context, msg *types.MsgCreateIssuer) (types.Issuer, error) {
	i := types.Issuer{
		Id: msg.Id, Owner: msg.Owner, Denom: types.IssuedDenom(msg.Id), Ceiling: msg.Ceiling, Outstanding: zero(), CreatedHeight: ctx.BlockHeight(),
	}
	owner, err := k.ownNamespace(ctx, i.Owner, i.Id)
	if err != nil {
		return i, err
	}
	if err := errors.Join(types.ValidateAmount(i.Ceiling), sdk.ValidateDenom(i.Denom)); err != nil {
		return i, err
	}
	old, err := k.Issuers.Get(ctx, i.Id)
	if err == nil {
		if old.Owner != i.Owner || !old.Ceiling.Equal(i.Ceiling) {
			err = errorsmod.Wrapf(pledgeway.ErrConflict, "issuer %s", i.Id)
		}
		return old, err
	}
	if !errors.Is(err, collections.ErrNotFound) {
		return i, err
	}
	return i, atomic(ctx, func(ctx sdk.Context) error {
		if err := k.policy.ClaimScope(ctx, i.Id, owner); err != nil {
			return err
		}
		emit(ctx, types.EventIssuerCreated, i.Id, attribute(types.AttributeOwner, i.Owner), attribute(types.AttributeAmount, i.Ceiling.String()))
		return k.Issuers.Set(ctx, i.Id, i)
	})
}

// SetMinter sets how much an account may owe the issuer.
func (k *Keeper) SetMinter(ctx sdk.Context, msg *types.MsgSetMinter) error {
	if _, err := pledgeway.Address("minter", msg.Minter); err != nil {
		return err
	}
	if msg.Ceiling.IsNil() || msg.Ceiling.IsNegative() || msg.Ceiling.GT(types.MaxAmount) {
		return errorsmod.Wrap(pledgeway.ErrLimit, "a ceiling must be 0 to 2^128")
	}
	return atomic(ctx, func(ctx sdk.Context) error {
		i, err := k.issuer(ctx, msg.Issuer)
		if err != nil {
			return err
		}
		if i.Owner != msg.Owner {
			return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%.80q does not own issuer %s", msg.Owner, i.Id)
		}
		m, err := k.minter(ctx, i.Id, msg.Minter)
		if errors.Is(err, pledgeway.ErrNotFound) {
			m = types.Minter{Issuer: i.Id, Minter: msg.Minter, Outstanding: zero()}
		} else if err != nil {
			return err
		}
		m.Ceiling = msg.Ceiling
		emit(ctx, types.EventMinterSet, i.Id, attribute(types.AttributeAccount, m.Minter), attribute(types.AttributeAmount, m.Ceiling.String()))
		return k.Minters.Set(ctx, collections.Join(m.Issuer, m.Minter), m)
	})
}

// Mint creates coins for the minter who signs.
func (k *Keeper) Mint(ctx sdk.Context, msg *types.MsgMint) (*types.MsgMintResponse, error) {
	res := &types.MsgMintResponse{Outstanding: zero()}
	err := k.once(ctx, msg.Minter, msg.OperationId, msg, res, func(ctx sdk.Context) (err error) {
		res.Outstanding, err = k.issue(ctx, msg.Issuer, msg.Minter, msg.OperationId, msg.Amount, true)
		return err
	})
	return res, err
}

// Burn destroys coins of the minter who signs.
func (k *Keeper) Burn(ctx sdk.Context, msg *types.MsgBurn) (*types.MsgBurnResponse, error) {
	res := &types.MsgBurnResponse{Outstanding: zero()}
	err := k.once(ctx, msg.Minter, msg.OperationId, msg, res, func(ctx sdk.Context) (err error) {
		res.Outstanding, err = k.issue(ctx, msg.Issuer, msg.Minter, msg.OperationId, msg.Amount, false)
		return err
	})
	return res, err
}

// issue mints or burns and moves the debt with it. The supply may never be
// above the debt, so coins made in any other way stop the issuer. It can be
// below, because holders may destroy coins elsewhere, which pays no debt.
func (k *Keeper) issue(ctx sdk.Context, id, account, operation string, amount sdkmath.Int, mint bool) (sdkmath.Int, error) {
	fail := func(err error) (sdkmath.Int, error) { return zero(), err }
	if err := types.ValidateAmount(amount); err != nil {
		return fail(err)
	}
	i, err := k.issuer(ctx, id)
	if err != nil {
		return fail(err)
	}
	m, err := k.minter(ctx, id, account)
	if err != nil {
		return fail(err)
	}
	before, err := k.supply(ctx, i)
	if err != nil {
		return fail(err)
	}
	change, event := amount, types.EventMinted
	if !mint {
		change, event = amount.Neg(), types.EventBurned
	}
	i.Outstanding, m.Outstanding = i.Outstanding.Add(change), m.Outstanding.Add(change)
	switch {
	case m.Outstanding.IsNegative():
		return fail(errorsmod.Wrapf(pledgeway.ErrLimit, "%s owes only %s", account, m.Outstanding.Sub(change)))
	case mint && m.Outstanding.GT(m.Ceiling):
		return fail(errorsmod.Wrapf(pledgeway.ErrLimit, "%s may owe %s", account, m.Ceiling))
	case mint && i.Outstanding.GT(i.Ceiling):
		return fail(errorsmod.Wrapf(pledgeway.ErrLimit, "issuer %s may have %s outstanding", id, i.Ceiling))
	}
	if err := errors.Join(k.Issuers.Set(ctx, id, i), k.Minters.Set(ctx, collections.Join(id, account), m)); err != nil {
		return fail(err)
	}
	coin := sdk.NewCoin(i.Denom, amount)
	marked := ctx.WithValue(moving{}, true)
	if mint {
		// A policy can stop new coins. It cannot stop a debt from being paid.
		if err := k.authorize(ctx, id, expected.ActionVaultIssue, account, account, coin, account+"/"+operation); err != nil {
			return fail(err)
		}
		err = k.mint(marked, account, coin)
	} else {
		err = k.burn(marked, account, coin)
	}
	if err != nil {
		return fail(err)
	}
	after, err := k.supply(ctx, i)
	if err != nil {
		return fail(err)
	}
	if !after.Equal(before.Add(change)) {
		return fail(errorsmod.Wrapf(sdkerrors.ErrLogic, "the supply of %s went from %s to %s", i.Denom, before, after))
	}
	emit(ctx, event, id, attribute(types.AttributeOperationID, operation), attribute(types.AttributeAccount, account), attribute(types.AttributeAmount, coin.String()))
	return m.Outstanding, nil
}

func (k *Keeper) supply(ctx sdk.Context, i types.Issuer) (sdkmath.Int, error) {
	supply := k.issuance.GetSupply(ctx, i.Denom).Amount
	if supply.GT(i.Outstanding) {
		return supply, errorsmod.Wrapf(sdkerrors.ErrLogic, "%s of %s exist and %s are owed", supply, i.Denom, i.Outstanding)
	}
	return supply, nil
}

func (k *Keeper) mint(ctx sdk.Context, account string, coin sdk.Coin) error {
	to := sdk.MustAccAddressFromBech32(account)
	if k.bank.BlockedAddr(to) {
		return errorsmod.Wrapf(sdkerrors.ErrUnauthorized, "%s is not allowed to receive funds", account)
	}
	if err := k.bank.IsSendEnabledCoins(ctx, coin); err != nil {
		return err
	}
	if err := k.issuance.MintCoins(ctx, types.ModuleName, sdk.NewCoins(coin)); err != nil {
		return err
	}
	return k.bank.SendCoinsFromModuleToAccount(ctx, types.ModuleName, to, sdk.NewCoins(coin))
}

func (k *Keeper) burn(ctx sdk.Context, account string, coin sdk.Coin) error {
	if err := k.bank.IsSendEnabledCoins(ctx, coin); err != nil {
		return err
	}
	if err := k.bank.SendCoinsFromAccountToModule(ctx, sdk.MustAccAddressFromBech32(account), types.ModuleName, sdk.NewCoins(coin)); err != nil {
		return err
	}
	return k.issuance.BurnCoins(ctx, types.ModuleName, sdk.NewCoins(coin))
}
