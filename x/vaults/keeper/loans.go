package keeper

import (
	"errors"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	"github.com/terra-money/core/v2/x/vaults/types"
)

// line returns a borrower's line with its interest up to date.
func (k *Keeper) line(ctx sdk.Context, p types.Pool, borrower string) (types.Line, error) {
	l, err := k.Lines.Get(ctx, collections.Join(p.Id, borrower))
	if err != nil {
		return l, notFound(err, "credit of %.80q in pool %s", borrower, p.Id)
	}
	l.Accrue(p)
	return l, nil
}

func (k *Keeper) setLine(ctx sdk.Context, p types.Pool, l types.Line) error {
	return errors.Join(k.Lines.Set(ctx, collections.Join(l.Pool, l.Borrower), l), k.setPool(ctx, p))
}

// SetLine opens, changes or ends a borrower's credit. A debt that is overdue
// or written off has to be dealt with first: a later date would hide it.
func (k *Keeper) SetLine(ctx sdk.Context, msg *types.MsgSetLine) error {
	if _, err := pledgeway.Address("borrower", msg.Borrower); err != nil {
		return err
	}
	if msg.Ceiling.IsNil() || msg.Ceiling.IsNegative() || msg.Ceiling.GT(types.MaxAmount) {
		return errorsmod.Wrap(pledgeway.ErrLimit, "a ceiling must be 0 to 2^128")
	}
	return atomic(ctx, func(ctx sdk.Context) error {
		p, err := k.managed(ctx, msg.Manager, msg.Pool)
		if err != nil {
			return err
		}
		if !p.Terms.Lends() {
			return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "pool %s does not lend", p.Id)
		}
		now := ctx.BlockTime().Unix()
		started := now + p.Terms.ExitDelaySeconds
		l, err := k.line(ctx, p, msg.Borrower)
		switch {
		case errors.Is(err, pledgeway.ErrNotFound):
			if err := k.roomForLine(ctx, p.Id); err != nil {
				return err
			}
			l = types.Line{
				Pool: p.Id, Borrower: msg.Borrower, Ceiling: zero(), ActiveUnixTime: started, RepayByUnixTime: started,
				Principal: zero(), Interest: zero(), DebtIndex: p.DebtIndex, WrittenOff: zero(),
			}
		case err != nil:
			return err
		case l.Overdue(now) || l.WrittenOff.IsPositive():
			return errorsmod.Wrapf(pledgeway.ErrState, "%s has a debt that is overdue or written off", l.Borrower)
		}
		if msg.Ceiling.IsZero() && l.Principal.IsZero() {
			emit(ctx, types.EventLineSet, p.Id, attribute(types.AttributeAccount, l.Borrower), attribute(types.AttributeAmount, "0"))
			return k.Lines.Remove(ctx, collections.Join(l.Pool, l.Borrower))
		}
		if msg.RepayByUnixTime < min(started, l.RepayByUnixTime) || msg.RepayByUnixTime <= now {
			return errorsmod.Wrapf(pledgeway.ErrState, "%s must have until %d to repay", l.Borrower, min(started, l.RepayByUnixTime))
		}
		if msg.Ceiling.GT(l.Ceiling) || msg.RepayByUnixTime > l.RepayByUnixTime {
			l.ActiveUnixTime = started
		}
		l.Ceiling, l.RepayByUnixTime = msg.Ceiling, msg.RepayByUnixTime
		emit(ctx, types.EventLineSet, p.Id,
			attribute(types.AttributeAccount, l.Borrower), attribute(types.AttributeAmount, l.Ceiling.String()))
		return k.setLine(ctx, p, l)
	})
}

func (k *Keeper) roomForLine(ctx sdk.Context, pool string) error {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	lines := 0
	if err := k.Lines.Walk(ctx, collections.NewPrefixedPairRange[string, string](pool), func(pairKey, types.Line) (bool, error) {
		lines++
		return false, nil
	}); err != nil {
		return err
	}
	if lines >= int(params.MaxLines) {
		return errorsmod.Wrapf(pledgeway.ErrLimit, "pool %s has %d lines", pool, lines)
	}
	return nil
}

// Draw lends cash to the borrower who signs. Exits that are due come first.
func (k *Keeper) Draw(ctx sdk.Context, msg *types.MsgDraw) (*types.MsgDrawResponse, error) {
	if err := types.ValidateAmount(msg.Amount); err != nil {
		return nil, err
	}
	res := &types.MsgDrawResponse{Principal: zero()}
	err := k.once(ctx, msg.Borrower, msg.OperationId, msg, res, func(ctx sdk.Context) error {
		p, err := k.pool(ctx, msg.Pool)
		if err != nil {
			return err
		}
		l, err := k.line(ctx, p, msg.Borrower)
		if err != nil {
			return err
		}
		if now := ctx.BlockTime().Unix(); now < l.ActiveUnixTime || now >= l.RepayByUnixTime {
			return errorsmod.Wrapf(pledgeway.ErrState, "the line is open from %d to %d", l.ActiveUnixTime, l.RepayByUnixTime)
		}
		if after := l.Principal.Add(msg.Amount); after.GT(l.Ceiling) {
			return errorsmod.Wrapf(pledgeway.ErrLimit, "%s may owe %s, not %s", l.Borrower, l.Ceiling, after)
		}
		if most := p.Borrowable(); msg.Amount.GT(most) {
			return errorsmod.Wrapf(pledgeway.ErrInsufficient, "pool %s can lend %s", p.Id, most)
		}
		if err := k.exitsWait(ctx, p); err != nil {
			return err
		}
		amount := sdk.NewCoin(p.Terms.Denom, msg.Amount)
		if err := k.authorize(ctx, p.Id, expected.ActionVaultDraw, l.Borrower, l.Borrower, amount, l.Borrower+"/"+msg.OperationId); err != nil {
			return err
		}
		p.Draw(&l, msg.Amount)
		if err := k.pay(ctx, &p, l.Borrower, amount); err != nil {
			return err
		}
		res.Principal = l.Principal
		emit(ctx, types.EventDrawn, p.Id,
			attribute(types.AttributeOperationID, msg.OperationId),
			attribute(types.AttributeAccount, l.Borrower), attribute(types.AttributeAmount, amount.String()))
		return k.setLine(ctx, p, l)
	})
	return res, err
}

// Repay takes a payment for a borrower: towards the debt, or towards a loss
// that was recognized.
func (k *Keeper) Repay(ctx sdk.Context, msg *types.MsgRepay) (*types.MsgRepayResponse, error) {
	if err := types.ValidateAmount(msg.Amount); err != nil {
		return nil, err
	}
	res := &types.MsgRepayResponse{Owed: zero()}
	err := k.once(ctx, msg.Payer, msg.OperationId, msg, res, func(ctx sdk.Context) error {
		p, err := k.pool(ctx, msg.Pool)
		if err != nil {
			return err
		}
		l, err := k.line(ctx, p, msg.Borrower)
		if err != nil {
			return err
		}
		// A written-off line gets no new credit, so there is only one debt.
		owed := l.Owed().Add(l.WrittenOff)
		if msg.Amount.GT(owed) {
			return errorsmod.Wrapf(pledgeway.ErrLimit, "%s owes %s", l.Borrower, owed)
		}
		amount := sdk.NewCoin(p.Terms.Denom, msg.Amount)
		if err := k.collect(ctx, &p, msg.Payer, amount); err != nil {
			return err
		}
		if l.WrittenOff.IsPositive() {
			p.Recover(&l, msg.Amount)
		} else {
			p.Repay(&l, msg.Amount)
		}
		res.Owed = l.Owed().Add(l.WrittenOff)
		emit(ctx, types.EventRepaid, p.Id,
			attribute(types.AttributeOperationID, msg.OperationId), attribute(types.AttributeAccount, l.Borrower),
			attribute(types.AttributeAmount, amount.String()), attribute(types.AttributeRemaining, res.Owed.String()))
		return k.setLine(ctx, p, l)
	})
	return res, err
}

// WriteOff recognizes an overdue loan as lost, which lets the pool be priced
// again. Exits that were waiting bear their part of it.
func (k *Keeper) WriteOff(ctx sdk.Context, msg *types.MsgWriteOff) (loss sdkmath.Int, err error) {
	if _, err := pledgeway.Address("signer", msg.Signer); err != nil {
		return loss, err
	}
	err = atomic(ctx, func(ctx sdk.Context) error {
		p, err := k.pool(ctx, msg.Pool)
		if err != nil {
			return err
		}
		l, err := k.line(ctx, p, msg.Borrower)
		if err != nil {
			return err
		}
		now := ctx.BlockTime().Unix()
		if !l.Overdue(now) {
			return errorsmod.Wrapf(pledgeway.ErrState, "the debt of %s is not overdue", l.Borrower)
		}
		if msg.Signer != p.Manager && now < l.RepayByUnixTime+p.Terms.GraceSeconds {
			return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "only the manager may write it off before %d", l.RepayByUnixTime+p.Terms.GraceSeconds)
		}
		loss = p.WriteOff(&l)
		emit(ctx, types.EventLossRecognized, p.Id,
			attribute(types.AttributeAccount, l.Borrower), attribute(types.AttributeAmount, loss.String()))
		return k.setLine(ctx, p, l)
	})
	return loss, err
}

// FundReserve adds to what pays the subsidy.
func (k *Keeper) FundReserve(ctx sdk.Context, msg *types.MsgFundReserve) (*types.MsgFundReserveResponse, error) {
	if err := types.ValidateAmount(msg.Amount); err != nil {
		return nil, err
	}
	res := &types.MsgFundReserveResponse{Reserve: zero()}
	err := k.once(ctx, msg.Sponsor, msg.OperationId, msg, res, func(ctx sdk.Context) error {
		p, err := k.pool(ctx, msg.Pool)
		if err != nil {
			return err
		}
		if p.Terms.SubsidyBps == 0 {
			return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "pool %s pays no subsidy", p.Id)
		}
		if err := k.collect(ctx, &p, msg.Sponsor, sdk.NewCoin(p.Terms.Denom, msg.Amount)); err != nil {
			return err
		}
		p.Reserve = p.Reserve.Add(msg.Amount)
		res.Reserve = p.Reserve
		emit(ctx, types.EventReserveFunded, p.Id,
			attribute(types.AttributeOperationID, msg.OperationId),
			attribute(types.AttributeAccount, msg.Sponsor), attribute(types.AttributeAmount, msg.Amount.String()))
		return k.setPool(ctx, p)
	})
	return res, err
}
