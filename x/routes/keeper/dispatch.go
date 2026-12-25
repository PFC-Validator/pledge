package keeper

import (
	"slices"
	"strconv"
	"time"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	transfertypes "github.com/cosmos/ibc-go/v11/modules/apps/transfer/types"
	clienttypes "github.com/cosmos/ibc-go/v11/modules/core/02-client/types"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	"github.com/terra-money/core/v2/x/routes/types"
)

// Dispatch sends a request's packet. by is whose authority is used and signer
// who sent the transaction. The packet and the record of it are one
// transaction, so a worker that stops at any point finds either both or
// neither, and trying again returns the packet that was sent.
func (k *Keeper) Dispatch(ctx sdk.Context, request, by, signer string) (types.Packet, error) {
	fail := func(err error) (types.Packet, error) { return types.Packet{}, err }
	j, err := k.load(ctx, request)
	if err != nil {
		return fail(err)
	}
	if !slices.Contains(append([]string{j.request.Terms.Applicant, j.route.Owner}, j.config.Operators...), by) {
		return fail(errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%.80q may not dispatch request %s", by, request))
	}
	if j.ibc.Packet != nil {
		return *j.ibc.Packet, nil
	}
	switch j.request.State {
	case types.RequestState_REQUEST_STATE_READY:
	case types.RequestState_REQUEST_STATE_AWAITING_MINT:
		return fail(pledgeway.WithReasons(errorsmod.Wrapf(pledgeway.ErrState, "no mint is confirmed for request %s", request), ReasonAwaitingMint))
	case types.RequestState_REQUEST_STATE_IN_FLIGHT:
		// Only a send hook that calls back in the middle of the send gets here.
		return fail(errorsmod.Wrapf(pledgeway.ErrState, "request %s is being sent", request))
	default:
		return fail(pledgeway.Terminal(errorsmod.Wrapf(pledgeway.ErrState, "request %s has ended without a packet", request)))
	}
	if j.request.Terms.Deadline.Reached(ctx) {
		return fail(pledgeway.Terminal(errorsmod.Wrapf(pledgeway.ErrExpired, "request %s", request)))
	}
	if j.route.ActiveVersion == 0 {
		return fail(pledgeway.WithReasons(errorsmod.Wrapf(pledgeway.ErrHeld, "route %s is stopped", j.route.Id), ReasonRouteStopped))
	}
	var packet types.Packet
	err = atomic(ctx, func(ctx sdk.Context) (err error) {
		packet, err = k.send(ctx, j, signer)
		return err
	})
	return packet, err
}

func (k *Keeper) send(ctx sdk.Context, j job, signer string) (types.Packet, error) {
	fail := func(err error) (types.Packet, error) { return types.Packet{}, err }
	r, c := j.request, j.config
	t, coin := r.Terms, sdk.Coin{Denom: r.Denom, Amount: r.Terms.AmountOut}
	l, err := k.spendable(ctx, r.Account, r.Denom)
	if err != nil {
		return fail(err)
	}
	if err := k.principal(ctx, sdk.MustAccAddressFromBech32(t.Applicant)); err != nil {
		return fail(err)
	}
	if err := k.verifyCorridor(ctx, c); err != nil {
		return fail(err)
	}
	remote, err := c.Ibc.Remote(t.Beneficiary)
	if err != nil {
		return fail(err)
	}
	decision, err := k.policy.ReserveBudget(ctx, action(types.ActionSend, t.Route, t.Applicant, signer, remote, coin, operation(types.ActionSend, r)))
	if err != nil {
		return fail(err)
	}
	// A grant that was withdrawn since the request was opened no longer counts.
	if err := authorized(j.route, t.Applicant, decision); err != nil {
		return fail(err)
	}
	if err := k.reserveRisk(ctx, &r, coin); err != nil {
		return fail(err)
	}

	// Stored before the send, whose hooks may run other code.
	r.State, r.Held = types.RequestState_REQUEST_STATE_IN_FLIGHT, r.Held.Sub(coin.Amount)
	if err := k.Requests.Set(ctx, t.Request, r); err != nil {
		return fail(err)
	}
	l.Held, l.InFlight = l.Held.Sub(coin.Amount), l.InFlight.Add(coin.Amount)
	if err := k.move(ctx, &l, types.Movement{
		Kind: types.MovementKind_MOVEMENT_KIND_SEND, Amount: coin.Amount, Request: t.Request, Evidence: types.SendEvidence(c.Ibc.Channel, t.Request),
	}); err != nil {
		return fail(err)
	}

	from := types.AccountAddress(r.Account)
	// Block time is what the destination's client will know of this chain.
	timeout := uint64(ctx.BlockTime().Add(time.Duration(c.Ibc.TimeoutSeconds) * time.Second).UnixNano())
	before := k.bank.GetBalance(ctx, from, coin.Denom).Amount
	sent, err := k.transfer.Transfer(ctx, transfertypes.NewMsgTransfer(
		transfertypes.PortID, c.Ibc.Channel, coin, from.String(), t.Beneficiary, clienttypes.ZeroHeight(), timeout, ""))
	if err != nil {
		return fail(err)
	}
	if left := before.Sub(k.bank.GetBalance(ctx, from, coin.Denom).Amount); !left.Equal(coin.Amount) {
		return fail(errorsmod.Wrapf(pledgeway.ErrInsufficient, "sending %s took %s from account %s", coin, left, r.Account))
	}

	packet := types.Packet{
		Port: transfertypes.PortID, Channel: c.Ibc.Channel, Sequence: sent.Sequence,
		CounterpartyPort: transfertypes.PortID, CounterpartyChannel: c.Ibc.CounterpartyChannel, TimeoutNanos: timeout,
		DataHash:         c.PacketHash(t),
		DestinationTrace: c.DestinationTrace,
		DestinationDenom: c.DestinationDenom(),
		Effect:           pledgeway.NewEffect(ctx, types.ModuleName, types.EffectSend, t.Request),
	}
	key := collections.Join(packet.Channel, packet.Sequence)
	if has, err := k.Packets.Has(ctx, key); err != nil {
		return fail(err)
	} else if has {
		return fail(errorsmod.Wrapf(pledgeway.ErrConflict, "packet %d of %s is known already", packet.Sequence, packet.Channel))
	}
	if err := k.Packets.Set(ctx, key, t.Request); err != nil {
		return fail(err)
	}
	j.ibc.Packet, j.ibc.State, j.ibc.Holder = &packet, types.LegState_LEG_STATE_SUBMITTED, types.Holder_HOLDER_IBC
	j.ibc.LastEvidence = types.PacketEvidence(packet.Channel, packet.Sequence, types.OutcomeSent)
	emit(ctx, types.EventLegSubmitted, t.Request,
		sdk.NewAttribute(types.AttributeLeg, strconv.FormatUint(uint64(j.ibc.Index), 10)),
		sdk.NewAttribute(types.AttributeChannel, packet.Channel),
		sdk.NewAttribute(types.AttributeSequence, strconv.FormatUint(packet.Sequence, 10)),
		sdk.NewAttribute(types.AttributeDenom, coin.Denom),
		sdk.NewAttribute(types.AttributeAmount, coin.Amount.String()),
		sdk.NewAttribute(types.AttributeRecipient, t.Beneficiary))
	return packet, k.setLeg(ctx, j.ibc)
}

type commandHandler struct{ k *Keeper }

// CommandHandler lets x/topics dispatch queued requests. It is registered
// there under types.HandlerDispatch.
func (k *Keeper) CommandHandler() expected.CommandHandler { return commandHandler{k} }

func (h commandHandler) decode(ctx sdk.Context, version uint32, body []byte) (types.DispatchCommand, error) {
	var c types.DispatchCommand
	if version != 1 {
		return c, pledgeway.Terminal(errorsmod.Wrapf(pledgeway.ErrNotAllowed, "version %d of %s", version, types.HandlerDispatch))
	}
	if err := pledgeway.DecodeCanonical(body, &c); err != nil {
		return c, pledgeway.Terminal(err)
	}
	params, err := h.k.Params.Get(ctx)
	if err != nil {
		return c, err
	}
	_, _, err = pledgeway.ParseRef(c.Request, params.MaxIdLength)
	return c, pledgeway.Terminal(err)
}

// Validate checks the body. The request may still be opened later.
func (h commandHandler) Validate(ctx sdk.Context, version uint32, body []byte) error {
	_, err := h.decode(ctx, version, body)
	return err
}

// Handle dispatches with the authority of whoever queued the command. While
// spending is held the command stays pending, and a command that has run
// returns the same effect again.
func (h commandHandler) Handle(ctx sdk.Context, req expected.CommandRequest) ([]pledgeway.EffectRef, error) {
	c, err := h.decode(ctx, req.Version, req.Body)
	if err != nil {
		return nil, err
	}
	packet, err := h.k.Dispatch(ctx, c.Request, req.Publisher, req.Executor)
	if err != nil {
		return nil, err
	}
	return []pledgeway.EffectRef{packet.Effect}, nil
}
