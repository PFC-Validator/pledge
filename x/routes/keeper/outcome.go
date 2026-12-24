package keeper

import (
	"bytes"
	"errors"
	"strconv"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	transfertypes "github.com/cosmos/ibc-go/v11/modules/apps/transfer/types"
	channeltypes "github.com/cosmos/ibc-go/v11/modules/core/04-channel/types"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/routes/types"
)

// OnAcknowledgement runs the transfer application for an acknowledgement and
// then records the outcome. x/ibc has verified the proof.
func (k *Keeper) OnAcknowledgement(ctx sdk.Context, packet channeltypes.Packet, acknowledgement []byte, app func(sdk.Context) error) error {
	return k.settlePacket(ctx, packet, app, func() (string, error) {
		var ack channeltypes.Acknowledgement
		if err := transfertypes.ModuleCdc.UnmarshalJSON(acknowledgement, &ack); err != nil {
			return "", evidence("cannot read the acknowledgement: %s", err)
		}
		if ack.Success() {
			return types.OutcomeSuccess, nil
		}
		return types.OutcomeError, nil
	})
}

// OnTimeout does the same for a timeout. Only x/ibc calls it, with a proof
// that the destination never received the packet and no longer can.
func (k *Keeper) OnTimeout(ctx sdk.Context, packet channeltypes.Packet, app func(sdk.Context) error) error {
	return k.settlePacket(ctx, packet, app, func() (string, error) { return types.OutcomeTimeout, nil })
}

// settlePacket ends a request's packet, once. A pause, a stopped route or a
// spent budget never gets in the way. An error leaves the packet as it was,
// to be relayed again.
func (k *Keeper) settlePacket(ctx sdk.Context, packet channeltypes.Packet, app func(sdk.Context) error, read func() (string, error)) error {
	id, err := k.Packets.Get(ctx, collections.Join(packet.SourceChannel, packet.Sequence))
	if packet.SourcePort != transfertypes.PortID || errors.Is(err, collections.ErrNotFound) {
		return app(ctx)
	} else if err != nil {
		return err
	}
	j, err := k.load(ctx, id)
	if err != nil {
		return err
	}
	if j.ibc.State != types.LegState_LEG_STATE_SUBMITTED {
		// The transfer application must not refund a second time.
		return errorsmod.Wrapf(pledgeway.ErrState, "packet %d of %s was settled as %s", packet.Sequence, packet.SourceChannel, j.ibc.State)
	}
	if !bytes.Equal(pledgeway.Hash(packet.Data), j.ibc.Packet.DataHash) {
		return evidence("packet %d of %s does not have the data that was sent", packet.Sequence, packet.SourceChannel)
	}
	outcome, err := read()
	if err != nil {
		return err
	}
	r := j.request
	account := types.AccountAddress(r.Account)
	before := k.bank.GetBalance(ctx, account, r.Denom).Amount
	if err := app(ctx); err != nil {
		return err
	}
	arrived := k.bank.GetBalance(ctx, account, r.Denom).Amount.Sub(before)
	proof := types.PacketEvidence(packet.SourceChannel, packet.Sequence, outcome)
	if err := k.use(ctx, proof, id); err != nil {
		return err
	}
	l, err := k.getLedger(ctx, r.Account, r.Denom)
	if err != nil {
		return err
	}
	amount := r.Terms.AmountOut
	l.InFlight = l.InFlight.Sub(amount)
	j.ibc.LastEvidence = proof
	attrs := []sdk.Attribute{
		sdk.NewAttribute(types.AttributeLeg, strconv.FormatUint(uint64(j.ibc.Index), 10)),
		sdk.NewAttribute(types.AttributeDenom, r.Denom),
		sdk.NewAttribute(types.AttributeAmount, amount.String()),
		sdk.NewAttribute(types.AttributeEvidence, proof),
	}
	refunded := false
	switch {
	case outcome == types.OutcomeSuccess:
		r.State, j.ibc.State, j.ibc.Holder = types.RequestState_REQUEST_STATE_DELIVERED, types.LegState_LEG_STATE_CONFIRMED, types.Holder_HOLDER_BENEFICIARY
		emit(ctx, types.EventLegConfirmed, id, append(attrs, sdk.NewAttribute(types.AttributeState, j.ibc.State.String()))...)
		err = k.close(ctx, j, types.Receipt{
			Outcome: types.Outcome_OUTCOME_DELIVERED, Recipient: r.Terms.Beneficiary, Denom: j.ibc.Packet.DestinationDenom, Amount: amount,
			Evidence: proof, Effect: pledgeway.NewEffect(ctx, types.ModuleName, types.EffectDelivery, id),
		})
	case arrived.GTE(amount):
		refunded = true
		r.State, j.ibc.State, j.ibc.Holder = types.RequestState_REQUEST_STATE_REFUNDED, types.LegState_LEG_STATE_REFUNDED, types.Holder_HOLDER_INTERMEDIATE
		r.Held, l.Held = r.Held.Add(amount), l.Held.Add(amount)
		emit(ctx, types.EventRefundConfirmed, id, attrs...)
		err = k.move(ctx, &l, types.Movement{Kind: types.MovementKind_MOVEMENT_KIND_REFUND, Amount: amount, Request: id, Evidence: proof})
	default:
		// A send restriction can take the refund elsewhere. The packet has
		// failed, but nothing may be released for money that is not here.
		r.State, j.ibc.State, j.ibc.Holder = types.RequestState_REQUEST_STATE_STRANDED, types.LegState_LEG_STATE_STRANDED, types.Holder_HOLDER_UNPROVEN
		emit(ctx, types.EventRefundMissing, id, attrs...)
	}
	if err != nil {
		return err
	}
	if err := k.settle(ctx, r, refunded, proof); err != nil {
		return err
	}
	if err := k.setLedger(ctx, l); err != nil {
		return err
	}
	if err := k.setLeg(ctx, j.ibc); err != nil {
		return err
	}
	return k.Requests.Set(ctx, id, r)
}
