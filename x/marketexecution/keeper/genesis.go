package keeper

import (
	"context"
	"errors"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	intents "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/marketexecution/types"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

func refuse(format string, args ...any) error {
	return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, format, args...)
}

// InitGenesis restores exported state. x/collateral and x/intents must have
// been restored first: every open order is compared with its intent, and every
// used reservation with the intent it backs.
func (k *Keeper) InitGenesis(ctx sdk.Context, g types.GenesisState) error {
	if err := g.Validate(); err != nil {
		return err
	}
	return atomic(ctx, func(ctx sdk.Context) error {
		if err := k.Params.Set(ctx, g.Params); err != nil {
			return err
		}
		for _, m := range g.Markets {
			if err := k.Markets.Set(ctx, m.Id, m); err != nil {
				return err
			}
		}
		for _, o := range g.Orders {
			if err := errors.Join(k.checkOrder(ctx, o), k.setOrder(ctx, o)); err != nil {
				return err
			}
		}
		for _, b := range g.Batches {
			if err := k.Batches.Set(ctx, collections.Join(b.Market, b.Number), b); err != nil {
				return err
			}
		}
		for _, f := range g.Fills {
			if err := errors.Join(
				k.Fills.Set(ctx, collections.Join3(f.Market, f.Batch, f.OrderId), f),
				k.FillsByOrder.Set(ctx, collections.Join(f.OrderId, f.Batch)),
			); err != nil {
				return err
			}
		}
		for _, t := range g.Trades {
			if err := k.Trades.Set(ctx, t.AcceptId, t); err != nil {
				return err
			}
		}
		for _, c := range g.CancelMarks {
			if err := k.CancelMarks.Set(ctx, collections.Join(c.Principal, c.OrderId), c); err != nil {
				return err
			}
		}
		for _, u := range g.Uses {
			if err := errors.Join(k.checkUse(ctx, u), k.Uses.Set(ctx, u.Reservation, u.IntentId)); err != nil {
				return err
			}
		}
		if message, broken := k.Invariant(ctx); broken {
			return refuse("%s", message)
		}
		return nil
	})
}

// checkOrder compares an order with its intent.
func (k *Keeper) checkOrder(ctx sdk.Context, o types.Order) error {
	i, err := k.intentFor(ctx, o.Id, expected.HandlerOrder)
	if err != nil {
		return err
	}
	m, err := k.market(ctx, o.Terms.Market)
	if err != nil {
		return err
	}
	signed, err := types.DecodeOrder(i.Doc)
	if err != nil {
		return err
	}
	if err := types.CheckOrder(i.Doc, signed, m, types.Ceilings()); err != nil {
		return err
	}
	filled := i.Doc.Quantity.Sub(i.Remaining)
	if signed != o.Terms || i.Doc.Principal != o.Principal || i.IsOpen() != (o.IsOpen() && !o.Collected) ||
		!o.Collected && !filled.Equal(o.Debited()) || o.Collected && !i.Remaining.IsZero() {
		return refuse("order %s does not match its intent", o.Id)
	}
	return nil
}

// checkUse compares a used reservation with the open intent that names it.
func (k *Keeper) checkUse(ctx sdk.Context, u types.Use) error {
	i, err := k.intents.GetIntent(ctx, u.IntentId)
	if err != nil {
		return err
	}
	t, err := k.intents.GetType(ctx, i.Doc.Type, i.Doc.TypeVersion)
	if err != nil {
		return err
	}
	f, err := fundingOf(t.Handler, i.Doc)
	if err != nil {
		return err
	}
	if t.Handler == expected.HandlerOrder {
		if _, err := k.order(ctx, u.IntentId); err != nil {
			return err
		}
	}
	r, err := k.funds.GetReservation(ctx, u.Reservation)
	if err != nil {
		return err
	}
	if !i.IsOpen() || f.reservation != u.Reservation || r.Handler != f.handler || r.Vault != f.vault || r.Denom != i.Doc.Denom ||
		!r.IsActive() || r.Remaining.LT(i.Remaining) {
		return refuse("reservation %s does not back intent %s", u.Reservation, u.IntentId)
	}
	return nil
}

func fundingOf(handler string, doc intents.IntentDoc) (funding, error) {
	switch handler {
	case expected.HandlerOrder:
		o, err := types.DecodeOrder(doc)
		return orderFunding(o), err
	case expected.HandlerQuote:
		q, err := types.CheckQuote(doc, types.Ceilings())
		return funding{handler, q.Vault, q.Reservation}, err
	case expected.HandlerAccept:
		a, err := types.CheckAccept(doc, types.Ceilings())
		return funding{handler, a.Vault, a.Reservation}, err
	}
	return funding{}, refuse("handler %s does not use reservations here", handler)
}

func values[K, V any](ctx context.Context, m collections.Map[K, V]) ([]V, error) {
	it, err := m.Iterate(ctx, nil)
	if err != nil {
		return nil, err
	}
	return it.Values()
}

// ExportGenesis returns the whole state in key order.
func (k *Keeper) ExportGenesis(ctx sdk.Context) (*types.GenesisState, error) {
	g := &types.GenesisState{}
	var err error
	if g.Params, err = k.Params.Get(ctx); err != nil {
		return nil, err
	}
	if g.Markets, err = values(ctx, k.Markets); err != nil {
		return nil, err
	}
	if g.Orders, err = values(ctx, k.Orders); err != nil {
		return nil, err
	}
	if g.Batches, err = values(ctx, k.Batches); err != nil {
		return nil, err
	}
	if g.Fills, err = values(ctx, k.Fills); err != nil {
		return nil, err
	}
	if g.Trades, err = values(ctx, k.Trades); err != nil {
		return nil, err
	}
	if g.CancelMarks, err = values(ctx, k.CancelMarks); err != nil {
		return nil, err
	}
	err = k.Uses.Walk(ctx, nil, func(reservation, id string) (bool, error) {
		g.Uses = append(g.Uses, types.Use{Reservation: reservation, IntentId: id})
		return false, nil
	})
	return g, err
}
