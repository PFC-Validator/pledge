package keeper

import (
	"context"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	intents "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/payments/types"
)

// InitGenesis restores exported state. x/intents must have been restored
// first, because every record is compared with the intent it came from.
func (k *Keeper) InitGenesis(ctx sdk.Context, g types.GenesisState) error {
	if err := g.Validate(); err != nil {
		return err
	}
	return atomically(ctx, func(ctx sdk.Context) error {
		if err := k.Params.Set(ctx, g.Params); err != nil {
			return err
		}
		for _, o := range g.OfferKeys {
			if err := k.OfferKeys.Set(ctx, o.Payee, o); err != nil {
				return err
			}
		}
		for _, p := range g.Payments {
			if err := k.importPayment(ctx, p); err != nil {
				return err
			}
		}
		for _, o := range g.OpenAuthorizations {
			i, s, err := k.authorized(ctx, o.Authorization)
			if err != nil {
				return err
			}
			if !i.IsOpen() || s.Charge.Payee != o.Payee || s.Charge.Id != o.ChargeId || s.Reservation != o.Reservation {
				return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "open authorization %s does not match its intent", o.Authorization)
			}
			if err := k.setOpen(ctx, o); err != nil {
				return err
			}
		}
		return nil
	})
}

// authorized returns an intent and the settlement it authorizes.
func (k *Keeper) authorized(ctx sdk.Context, id string) (intents.Intent, types.SettlePayload, error) {
	i, err := k.intents.GetIntent(ctx, id)
	if err != nil {
		return i, types.SettlePayload{}, err
	}
	s, err := types.Terms(i.Doc, types.Ceilings())
	return i, s, err
}

func (k *Keeper) importPayment(ctx sdk.Context, p types.Payment) error {
	i, s, err := k.authorized(ctx, p.Authorization)
	if err != nil {
		return err
	}
	if i.State != intents.IntentState_INTENT_STATE_FILLED || i.Doc.Principal != p.Payer || !s.Charge.SameTerms(p.Charge) || s.Charge.Expires != p.Charge.Expires {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "the payment of charge %s does not match its intent", p.Charge.Ref())
	}
	key := collections.Join(p.Charge.Payee, p.Charge.Id)
	if err := k.Payments.Set(ctx, key, p); err != nil {
		return err
	}
	if err := k.Authorizations.Set(ctx, p.Authorization, key); err != nil {
		return err
	}
	if p.Charge.RefundOf == "" {
		return nil
	}
	refunded, err := k.refunded(ctx, p.Payer, p.Charge.RefundOf)
	if err != nil {
		return err
	}
	return k.Refunded.Set(ctx, collections.Join(p.Payer, p.Charge.RefundOf), refunded.Add(p.Charge.Amount))
}

func values[K, V any](ctx context.Context, m collections.Map[K, V]) ([]V, error) {
	it, err := m.Iterate(ctx, nil)
	if err != nil {
		return nil, err
	}
	return it.Values()
}

// ExportGenesis returns the whole state in key order. The refunded amounts are
// the sums of the refunds in it.
func (k *Keeper) ExportGenesis(ctx sdk.Context) (*types.GenesisState, error) {
	g := &types.GenesisState{}
	var err error
	if g.Params, err = k.Params.Get(ctx); err != nil {
		return nil, err
	}
	if g.OfferKeys, err = values(ctx, k.OfferKeys); err != nil {
		return nil, err
	}
	if g.Payments, err = values(ctx, k.Payments); err != nil {
		return nil, err
	}
	g.OpenAuthorizations, err = values(ctx, k.Open)
	return g, err
}
