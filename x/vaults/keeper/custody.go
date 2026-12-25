package keeper

import (
	"errors"
	"strconv"

	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	collateralkeeper "github.com/terra-money/core/v2/x/collateral/keeper"
	collateral "github.com/terra-money/core/v2/x/collateral/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	policy "github.com/terra-money/core/v2/x/policy/types"
	"github.com/terra-money/core/v2/x/vaults/types"
)

type collateralCustody struct{ *collateralkeeper.Keeper }

// CollateralCustody lets x/collateral hold the pools' coins.
func CollateralCustody(k *collateralkeeper.Keeper) expected.PoolCustody { return collateralCustody{k} }

func (c collateralCustody) Credited(ctx sdk.Context, vault, denom string) (sdkmath.Int, error) {
	res, err := collateralkeeper.NewQueryServerImpl(c.Keeper).Available(ctx, &collateral.QueryAvailableRequest{Vault: vault, Denom: denom})
	if err != nil {
		return sdkmath.Int{}, err
	}
	return res.Credited, nil
}

// claimNamespace takes the namespace of the custody vaults. If someone else
// had it, they could open a vault under a future pool's name.
func (k *Keeper) claimNamespace(ctx sdk.Context) error {
	custody := types.CustodyAddress()
	owner, err := k.policy.NamespaceOwner(ctx, types.Namespace)
	if errors.Is(err, pledgeway.ErrNotFound) {
		_, err = k.namespaces.CreateNamespace(ctx, &policy.MsgCreateNamespace{Owner: custody.String(), Name: types.Namespace})
		return err
	}
	if err == nil && !owner.Equals(custody) {
		err = errorsmod.Wrapf(pledgeway.ErrConflict, "namespace %s belongs to %s", types.Namespace, owner)
	}
	return err
}

func (k *Keeper) createCustody(ctx sdk.Context, p types.Pool) error {
	return k.custody.CreateVault(ctx, &collateral.MsgCreateVault{
		Owner: types.CustodyAddress().String(), Id: p.Custody, Denoms: p.Terms.Denoms(), Backend: collateral.Backend_BACKEND_ESCROW,
	})
}

// nextOperation names the pool's next movement in x/collateral.
func nextOperation(p *types.Pool) string {
	p.Operations++
	return pledgeway.HashHex([]byte(p.Id + "/" + strconv.FormatUint(p.Operations, 10)))
}

// collect takes coins into the pool's custody. The caller books them.
// x/collateral refuses the deposit unless all of them arrived.
func (k *Keeper) collect(ctx sdk.Context, p *types.Pool, from string, amount sdk.Coin) error {
	sender, err := pledgeway.Address("sender", from)
	if err != nil {
		return err
	}
	if err := k.bank.IsSendEnabledCoins(ctx, amount); err != nil {
		return err
	}
	ctx = ctx.WithValue(moving{}, true)
	custody := types.CustodyAddress()
	if err := k.bank.SendCoins(ctx, sender, custody, sdk.NewCoins(amount)); err != nil {
		return err
	}
	_, err = k.custody.Deposit(ctx, &collateral.MsgDeposit{
		Depositor: custody.String(), OperationId: nextOperation(p), Vault: p.Custody, Amount: amount,
	})
	return err
}

// pay sends coins out of the pool's custody. The caller has already taken
// them off its record.
func (k *Keeper) pay(ctx sdk.Context, p *types.Pool, to string, amount sdk.Coin) error {
	_, err := k.custody.Withdraw(ctx.WithValue(moving{}, true), &collateral.MsgWithdraw{
		Signer: types.CustodyAddress().String(), OperationId: nextOperation(p), Vault: p.Custody, Amount: amount, Recipient: to,
	})
	return err
}

// guarded is atomic for work that no transaction pays for. It bounds the gas
// and turns a panic, such as one for using too much, into an error.
func guarded(ctx sdk.Context, gas uint64, do func(sdk.Context) error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = errorsmod.Wrap(sdkerrors.ErrPanic, "the operation stopped")
		}
	}()
	return atomic(ctx.WithGasMeter(storetypes.NewGasMeter(gas)), do)
}

// payRequest pays what a request is owed. The record changes only when the
// payment succeeds. When it fails, the amount stays owed and Claim can pay it.
func (k *Keeper) payRequest(ctx sdk.Context, p *types.Pool, r *types.Request) error {
	if !r.Payable.IsPositive() {
		return nil
	}
	pool, request := *p, *r
	amount := sdk.NewCoin(p.Terms.Denom, r.Payable)
	pool.Payable, request.Payable, request.Paid = pool.Payable.Sub(amount.Amount), zero(), request.Paid.Add(amount.Amount)
	operation := strconv.FormatUint(r.Id, 10) + "/" + strconv.FormatUint(p.Operations+1, 10)
	if err := k.authorize(ctx, p.Id, expected.ActionVaultRedeem, r.Owner, r.Owner, amount, operation); err != nil {
		return err
	}
	if err := k.pay(ctx, &pool, r.Owner, amount); err != nil {
		return err
	}
	*p, *r = pool, request
	emit(ctx, types.EventClaimPaid, p.Id,
		attribute(types.AttributeRequest, strconv.FormatUint(r.Id, 10)),
		attribute(types.AttributeOperationID, r.OperationId),
		attribute(types.AttributeOwner, r.Owner),
		attribute(types.AttributeAmount, amount.String()))
	return nil
}
