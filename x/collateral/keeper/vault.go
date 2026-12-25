package keeper

import (
	"errors"
	"slices"

	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/collateral/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	policytypes "github.com/terra-money/core/v2/x/policy/types"
)

// CreateVault opens an empty vault in a namespace the owner owns. The same
// request again changes nothing.
func (k *Keeper) CreateVault(ctx sdk.Context, msg *types.MsgCreateVault) error {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	v := types.Vault{
		Id: msg.Id, Owner: msg.Owner, Funders: msg.Funders, Handlers: msg.Handlers, Denoms: msg.Denoms,
		Backend: msg.Backend, CreatedHeight: ctx.BlockHeight(),
	}
	if err := v.Validate(params); err != nil {
		return err
	}
	owner, err := k.policy.NamespaceOwner(ctx, pledgeway.Namespace(v.Id))
	if err != nil {
		return err
	}
	if owner.String() != v.Owner {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%s does not own namespace %s", v.Owner, pledgeway.Namespace(v.Id))
	}
	old, err := k.GetVault(ctx, v.Id)
	if err == nil && !old.SameTerms(v) {
		return errorsmod.Wrapf(pledgeway.ErrConflict, "vault %s", v.Id)
	}
	if err == nil || !errors.Is(err, pledgeway.ErrNotFound) {
		return err
	}
	return atomic(ctx, func(ctx sdk.Context) error {
		// Otherwise someone else could write the vault's first rules and grant
		// themselves its funds.
		if err := k.policy.ClaimScope(ctx, v.Id, owner); err != nil {
			return err
		}
		emit(ctx, types.EventVaultCreated, v.Id, sdk.NewAttribute(types.AttributeOwner, v.Owner))
		return k.Vaults.Set(ctx, v.Id, v)
	})
}

// Deposit moves funds from the owner or a funder into a vault.
func (k *Keeper) Deposit(ctx sdk.Context, msg *types.MsgDeposit) (*types.MsgDepositResponse, error) {
	depositor, err := pledgeway.Address("depositor", msg.Depositor)
	if err != nil {
		return nil, err
	}
	res := new(types.MsgDepositResponse)
	err = k.once(ctx, msg.Depositor, msg.OperationId, msg, res, func(ctx sdk.Context) error {
		vault, err := k.vaultFor(ctx, msg.Vault, msg.Amount)
		if err != nil {
			return err
		}
		if msg.Depositor != vault.Owner && !slices.Contains(vault.Funders, msg.Depositor) {
			return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%s is neither the owner nor a funder of vault %s", msg.Depositor, vault.Id)
		}
		if err := k.custody.credit(ctx, vault, depositor, msg.Amount); err != nil {
			return err
		}
		ledger, err := k.adjust(ctx, vault.Id, msg.Amount.Denom, msg.Amount.Amount, sdkmath.ZeroInt())
		if err != nil {
			return err
		}
		res.Available = ledger.Available()
		emit(ctx, types.EventDepositCredited, vault.Id,
			sdk.NewAttribute(types.AttributeOperationID, msg.OperationId),
			sdk.NewAttribute(types.AttributeDepositor, msg.Depositor),
			sdk.NewAttribute(types.AttributeDenom, msg.Amount.Denom),
			sdk.NewAttribute(types.AttributeAmount, msg.Amount.Amount.String()))
		return nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// Withdraw pays available funds out for the owner or a granted principal.
func (k *Keeper) Withdraw(ctx sdk.Context, msg *types.MsgWithdraw) (*types.MsgWithdrawResponse, error) {
	if _, err := pledgeway.Address("signer", msg.Signer); err != nil {
		return nil, err
	}
	recipient, err := pledgeway.Address("recipient", msg.Recipient)
	if err != nil {
		return nil, err
	}
	res := new(types.MsgWithdrawResponse)
	err = k.once(ctx, msg.Signer, msg.OperationId, msg, res, func(ctx sdk.Context) error {
		vault, err := k.vaultFor(ctx, msg.Vault, msg.Amount)
		if err != nil {
			return err
		}
		decision, err := k.policy.Authorize(ctx, policytypes.Action{
			Scope: vault.Id, Action: expected.ActionWithdraw, Principal: msg.Signer, Signer: msg.Signer,
			Denom: msg.Amount.Denom, Amount: msg.Amount.Amount, Recipient: msg.Recipient,
			// No reservation can produce this prefix.
			Operation: expected.ActionWithdraw + "/" + msg.Signer + "/" + msg.OperationId,
		})
		if err != nil {
			return err
		}
		if err := requireGrant(vault, msg.Signer, decision); err != nil {
			return err
		}
		if err := k.requireAvailable(ctx, vault, msg.Amount); err != nil {
			return err
		}
		if err := k.chargeRisk(ctx, vault.Id, expected.ActionWithdraw, expected.ActionWithdraw+"/"+msg.Signer+"/"+msg.OperationId, msg.Amount, msg.Recipient); err != nil {
			return err
		}
		ledger, err := k.adjust(ctx, vault.Id, msg.Amount.Denom, msg.Amount.Amount.Neg(), sdkmath.ZeroInt())
		if err != nil {
			return err
		}
		if err := k.custody.pay(ctx, vault, recipient, msg.Amount); err != nil {
			return err
		}
		res.Available = ledger.Available()
		emit(ctx, types.EventAvailableWithdrawn, vault.Id,
			sdk.NewAttribute(types.AttributeOperationID, msg.OperationId),
			sdk.NewAttribute(types.AttributePrincipal, msg.Signer),
			sdk.NewAttribute(types.AttributeRecipient, msg.Recipient),
			sdk.NewAttribute(types.AttributeDenom, msg.Amount.Denom),
			sdk.NewAttribute(types.AttributeAmount, msg.Amount.Amount.String()))
		return nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// response is a generated response message.
type response interface {
	pledgeway.Marshaler
	Unmarshal([]byte) error
}

// once runs an operation the first time its signer sends it, all or nothing.
func (k *Keeper) once(ctx sdk.Context, signer, operation string, msg pledgeway.Marshaler, res response, do func(sdk.Context) error) error {
	return atomic(ctx, func(ctx sdk.Context) error {
		return k.Operations.Once(ctx, signer, operation, msg, res, func() error { return do(ctx) })
	})
}

// vaultFor returns the vault after checking an amount it is to move.
func (k *Keeper) vaultFor(ctx sdk.Context, id string, amount sdk.Coin) (types.Vault, error) {
	if err := types.ValidateCoin(amount); err != nil {
		return types.Vault{}, err
	}
	vault, err := k.GetVault(ctx, id)
	if err != nil {
		return vault, err
	}
	if !slices.Contains(vault.Denoms, amount.Denom) {
		return vault, errorsmod.Wrapf(pledgeway.ErrNotAllowed, "vault %s does not permit %s", vault.Id, amount.Denom)
	}
	return vault, nil
}
