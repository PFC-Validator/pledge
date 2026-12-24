// Package keeper implements two-asset pools whose every entry point checks the
// curve, the reserves and the price before anything moves. Rolling limits and
// restrictions are the pool's scope in x/operationalrisk.
package keeper

import (
	"encoding/hex"
	"slices"
	"strconv"

	"cosmossdk.io/collections"
	corestore "cosmossdk.io/core/store"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/codec"
	sdk "github.com/cosmos/cosmos-sdk/types"

	operationalrisk "github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	"github.com/terra-money/core/v2/x/pledgeway/market"
	policytypes "github.com/terra-money/core/v2/x/policy/types"
	"github.com/terra-money/core/v2/x/poolguard/types"
)

type (
	numberKey = collections.Pair[string, uint64]
	shareKey  = collections.Pair[string, string]
	dueKey    = collections.Pair[int64, string]
)

// Keeper owns the pools, their shares and their custody.
type Keeper struct {
	authority string
	policy    expected.Policy
	risk      expected.OperationalRisk
	prices    expected.ReferencePrices
	escrow    market.Escrow

	Schema collections.Schema
	Params collections.Item[types.Params]
	Pools  collections.Map[string, types.Pool]
	Guards collections.Map[numberKey, types.GuardRecord]
	// Pending is each pool's next guard, if it has one.
	Pending  collections.Map[string, types.PendingGuard]
	Shares   collections.Map[shareKey, types.Share]
	Receipts collections.Map[numberKey, types.Receipt]
	// Due lists the approved guards by the height at which they apply.
	Due        collections.KeySet[dueKey]
	Operations pledgeway.Operations
}

// NewKeeper wires the keeper. risk is this module's own handle.
func NewKeeper(
	cdc codec.BinaryCodec, store corestore.KVStoreService, bank expected.Bank, policy expected.Policy,
	risk expected.OperationalRisk, prices expected.ReferencePrices, authority string,
) *Keeper {
	sb := collections.NewSchemaBuilder(store)
	str, numbered := collections.StringKey, collections.PairKeyCodec(collections.StringKey, collections.Uint64Key)
	k := &Keeper{
		authority: authority, policy: policy, risk: risk, prices: prices, escrow: market.NewEscrow(bank, types.ModuleName),
		Params:     collections.NewItem(sb, types.ParamsKey, "params", codec.CollValue[types.Params](cdc)),
		Pools:      collections.NewMap(sb, types.PoolsKey, "pools", str, codec.CollValue[types.Pool](cdc)),
		Guards:     collections.NewMap(sb, types.GuardsKey, "guards", numbered, codec.CollValue[types.GuardRecord](cdc)),
		Pending:    collections.NewMap(sb, types.PendingKey, "pending", str, codec.CollValue[types.PendingGuard](cdc)),
		Shares:     collections.NewMap(sb, types.SharesKey, "shares", collections.PairKeyCodec(str, str), codec.CollValue[types.Share](cdc)),
		Receipts:   collections.NewMap(sb, types.ReceiptsKey, "receipts", numbered, codec.CollValue[types.Receipt](cdc)),
		Due:        collections.NewKeySet(sb, types.DueKey, "due", collections.PairKeyCodec(collections.Int64Key, str)),
		Operations: pledgeway.NewOperations(sb, types.OperationsKey, cdc),
	}
	schema, err := sb.Build()
	if err != nil {
		panic(err)
	}
	k.Schema = schema
	return k
}

// GetPool returns a pool as it is stored, without a guard that is due, or
// pledgeway.ErrNotFound.
func (k *Keeper) GetPool(ctx sdk.Context, id string) (types.Pool, error) {
	p, err := k.Pools.Get(ctx, id)
	return p, market.NotFound(err, "pool", id)
}

// SubjectOwner makes a pool's owner the owner of its scope.
func (k *Keeper) SubjectOwner(ctx sdk.Context, ref string) (sdk.AccAddress, error) {
	p, err := k.GetPool(ctx, ref)
	if err != nil {
		return nil, err
	}
	return sdk.AccAddressFromBech32(p.Owner)
}

// share returns an owner's account with its fees counted up to now.
func (k *Keeper) share(ctx sdk.Context, p types.Pool, owner string) (types.Share, error) {
	s, found, err := market.Lookup(ctx, k.Shares, collections.Join(p.Id, owner))
	if err != nil {
		return s, err
	}
	if !found {
		return types.NewShare(p, owner), nil
	}
	s.Settle(p)
	return s, nil
}

// gap is how much of asset i custody does not have.
func (k *Keeper) gap(ctx sdk.Context, p types.Pool, i int) sdkmath.Int {
	return sdkmath.MaxInt(sdkmath.ZeroInt(), p.Owed(i).Sub(k.escrow.Held(ctx, p.Id, p.Denoms[i])))
}

func scope(id string) string { return operationalrisk.ScopeID(operationalrisk.TypePool, id) }

// operation makes a signer's operation ID unique on the chain.
func operation(signer, id string) string { return types.ModuleName + "/" + signer + "/" + id }

// authorize asks every policy about an action that somebody chose to take.
func (k *Keeper) authorize(ctx sdk.Context, p types.Pool, r types.Receipt, amount sdk.Coin) error {
	_, err := k.policy.Authorize(ctx, policytypes.Action{
		Scope: p.Id, Action: r.Action, Principal: r.Account, Signer: r.Account, Denom: amount.Denom, Amount: amount.Amount,
		Recipient: r.Account, Operation: operation(r.Account, r.OperationId),
	})
	return err
}

// charge asks the pool's scope and records what it charged.
func (k *Keeper) charge(ctx sdk.Context, r *types.Receipt, needed bool, amounts []sdk.Coin) (operationalrisk.Operation, error) {
	req := operationalrisk.Request{Scope: scope(r.Pool), Action: r.Action, Operation: operation(r.Account, r.OperationId)}
	for _, a := range amounts {
		req.Amounts = append(req.Amounts, operationalrisk.Amount{Measure: a.Denom, Amount: a.Amount})
	}
	op, err := market.Consume(ctx, k.risk, needed, req)
	r.RiskOperation = op.Operation
	return op, err
}

// finish saves an operation and then moves the coins of its receipt. The
// receipt binds the state before and after, and custody has to change by
// exactly what it says.
func (k *Keeper) finish(ctx sdk.Context, before, after types.Pool, s types.Share, r *types.Receipt) error {
	after.LastReceipt++
	r.Id, r.Height = after.LastReceipt, ctx.BlockHeight()
	r.GuardVersion, r.Curve = after.Guard.Version, after.Guard.Curve.Kind
	var err error
	if r.Before, err = before.Digest(ctx.ChainID()); err != nil {
		return err
	}
	if r.After, err = after.Digest(ctx.ChainID()); err != nil {
		return err
	}
	if err := k.Receipts.Set(ctx, collections.Join(r.Pool, r.Id), *r); err != nil {
		return err
	}
	if err := k.Pools.Set(ctx, after.Id, after); err != nil {
		return err
	}
	if key := collections.Join(s.Pool, s.Owner); s.Empty() {
		err = k.Shares.Remove(ctx, key)
	} else {
		err = k.Shares.Set(ctx, key, s)
	}
	if err != nil {
		return err
	}

	account, err := pledgeway.Address("account", r.Account)
	if err != nil {
		return err
	}
	var want [2]sdkmath.Int
	for i, d := range after.Denoms {
		want[i] = k.escrow.Held(ctx, after.Id, d)
	}
	for _, c := range r.Paid {
		i, err := after.Index(c.Denom)
		if err != nil {
			return err
		}
		want[i] = want[i].Add(c.Amount)
		if err := k.escrow.Receive(ctx, after.Id, account, c); err != nil {
			return err
		}
	}
	for _, c := range r.Received {
		i, err := after.Index(c.Denom)
		if err != nil {
			return err
		}
		want[i] = want[i].Sub(c.Amount)
		if err := k.escrow.Pay(ctx, after.Id, account, c); err != nil {
			return err
		}
	}
	for i, d := range after.Denoms {
		if held := k.escrow.Held(ctx, after.Id, d); !held.Equal(want[i]) {
			return errorsmod.Wrapf(pledgeway.ErrState, "pool %s has %s%s after the operation and should have %s", after.Id, held, d, want[i])
		}
	}
	emit(ctx, "PoolOperation", after.Id,
		attr("receipt", strconv.FormatUint(r.Id, 10)), attr("operation_id", r.OperationId), attr("action", r.Action), attr("account", r.Account),
		attr("guard_version", strconv.FormatUint(r.GuardVersion, 10)), attr("paid", sdk.Coins(r.Paid).String()), attr("received", sdk.Coins(r.Received).String()),
		attr("minted", r.Minted.String()), attr("burned", r.Burned.String()), attr("state", hex.EncodeToString(r.After)))
	return nil
}

func newReceipt(p types.Pool, action, account, operation string) types.Receipt {
	zero := sdkmath.ZeroInt()
	return types.Receipt{Pool: p.Id, Action: action, Account: account, OperationId: operation, Minted: zero, Burned: zero, PriceBefore: zero, PriceAfter: zero}
}

// positiveCoins lists both assets without the ones that are zero.
func positiveCoins(p types.Pool, amounts []sdkmath.Int) []sdk.Coin {
	var out []sdk.Coin
	for i, a := range amounts {
		if a.IsPositive() {
			out = append(out, p.Coin(i, a))
		}
	}
	return slices.Clip(out)
}

func emit(ctx sdk.Context, event, id string, attrs ...sdk.Attribute) {
	ctx.EventManager().EmitEvent(sdk.NewEvent(event,
		sdk.NewAttribute("module_version", types.ModuleVersion),
		sdk.NewAttribute("object_id", id),
	).AppendAttributes(attrs...))
}

func attr(key, value string) sdk.Attribute { return sdk.NewAttribute(key, value) }
