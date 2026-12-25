package keeper

import (
	"bytes"
	"errors"
	"strconv"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/routes/cctp"
	"github.com/terra-money/core/v2/x/routes/types"
)

// CCTP authenticates the evidence of a CCTP leg that mints on this chain's
// domain. A real implementation needs the domain's own contracts, an
// authenticated finality source for the burn, and the issuer's support.
type CCTP interface {
	// Name is what a route configuration calls the adapter.
	Name() string
	// Simulated is true unless burns, attestations and mints are real. It is
	// stored with each leg and receipt.
	Simulated() bool
	Description() string
	// CheckBurn authenticates a report of a burn.
	CheckBurn(ctx sdk.Context, config types.CCTPConfig, reporter string, burn types.Burn) error
	// CheckAttestation verifies the attesters' signatures and nothing else.
	CheckAttestation(ctx sdk.Context, message, attestation []byte) error
	// FinalizedMint returns a mint that can no longer be undone. The adapter
	// has to announce each mint in the transaction in which its money arrives,
	// so that it is expected in the account before a request confirms it.
	FinalizedMint(ctx sdk.Context, id string) (types.Mint, error)
}

// EnableCCTP makes an adapter available to routes. The application calls it
// while it wires the keepers.
func (k *Keeper) EnableCCTP(a CCTP) {
	if _, ok := k.adapters[a.Name()]; ok {
		panic("routes: CCTP adapter " + a.Name() + " is enabled twice")
	}
	k.adapters[a.Name()] = a
}

func (k *Keeper) adapter(name string) (CCTP, error) {
	a, ok := k.adapters[name]
	if !ok {
		return nil, errorsmod.Wrapf(pledgeway.ErrNotAllowed, "CCTP adapter %s is not enabled", name)
	}
	return a, nil
}

// cctpJob loads a request that has a CCTP leg.
func (k *Keeper) cctpJob(ctx sdk.Context, request string) (job, CCTP, error) {
	j, err := k.load(ctx, request)
	if err != nil {
		return j, nil, err
	}
	if j.cctp == nil {
		return j, nil, errorsmod.Wrapf(pledgeway.ErrState, "request %s has no CCTP leg", request)
	}
	a, err := k.adapter(j.cctp.Adapter)
	return j, a, err
}

// announce counts a mint whose money has just arrived. The account is
// expected to have it, though the ledger does not count it yet.
func (k *Keeper) announce(ctx sdk.Context, m types.Mint) error {
	total, err := k.unconfirmed(ctx, m.Recipient, m.Denom)
	if err != nil {
		return err
	}
	return k.Unconfirmed.Set(ctx, collections.Join(m.Recipient, m.Denom), total.Add(m.Amount))
}

// match takes a mint off the total, because a movement counts it from now on.
func (k *Keeper) match(ctx sdk.Context, m types.Mint) error {
	total, err := k.unconfirmed(ctx, m.Recipient, m.Denom)
	if err != nil {
		return err
	}
	key, left := collections.Join(m.Recipient, m.Denom), total.Sub(m.Amount)
	switch {
	case left.IsNegative():
		return errorsmod.Wrapf(pledgeway.ErrState, "mint %s was never announced", m.Id)
	case left.IsZero():
		return k.Unconfirmed.Remove(ctx, key)
	}
	return k.Unconfirmed.Set(ctx, key, left)
}

func (k *Keeper) unconfirmed(ctx sdk.Context, recipient, denom string) (sdkmath.Int, error) {
	total, err := k.Unconfirmed.Get(ctx, collections.Join(recipient, denom))
	if errors.Is(err, collections.ErrNotFound) {
		return sdkmath.ZeroInt(), nil
	}
	return total, err
}

// outOfTurn refuses evidence that came before what it builds on. The sender
// can try again later.
func outOfTurn(j job, needs string) error {
	return errorsmod.Wrapf(pledgeway.ErrState, "the CCTP leg of request %s is %s and has no %s yet", j.request.Terms.Request, j.cctp.State, needs)
}

func conflict(j job, what string) error {
	return errorsmod.Wrapf(pledgeway.ErrConflict, "request %s already has another %s", j.request.Terms.Request, what)
}

// advance stores a CCTP leg's next state.
func (k *Keeper) advance(ctx sdk.Context, j job, state types.LegState, evidence string) error {
	j.cctp.State, j.cctp.LastEvidence = state, evidence
	if err := k.use(ctx, evidence, j.request.Terms.Request); err != nil {
		return err
	}
	emit(ctx, types.EventLegConfirmed, j.request.Terms.Request,
		sdk.NewAttribute(types.AttributeLeg, strconv.FormatUint(uint64(j.cctp.Index), 10)),
		sdk.NewAttribute(types.AttributeState, state.String()),
		sdk.NewAttribute(types.AttributeSimulated, strconv.FormatBool(j.cctp.Simulated)),
		sdk.NewAttribute(types.AttributeEvidence, evidence))
	return k.setLeg(ctx, *j.cctp)
}

// ReportBurn records where the source domain burned the money. The report
// moves nothing.
func (k *Keeper) ReportBurn(ctx sdk.Context, msg *types.MsgReportBurn) error {
	if err := msg.Burn.Validate(); err != nil {
		return err
	}
	j, a, err := k.cctpJob(ctx, msg.Request)
	if err != nil {
		return err
	}
	if err := a.CheckBurn(ctx, *j.config.Cctp, msg.Observer, msg.Burn); err != nil {
		return err
	}
	if j.cctp.Burn != nil {
		if *j.cctp.Burn == msg.Burn {
			return nil
		}
		return conflict(j, "burn")
	}
	return atomic(ctx, func(ctx sdk.Context) error {
		j.cctp.Burn, j.cctp.Holder, j.ibc.Holder = &msg.Burn, types.Holder_HOLDER_CCTP, types.Holder_HOLDER_CCTP
		if err := k.setLeg(ctx, j.ibc); err != nil {
			return err
		}
		return k.advance(ctx, j, types.LegState_LEG_STATE_BURNED, types.BurnEvidence(j.config.Cctp.SourceDomain, msg.Burn))
	})
}

// ConfirmAttestation checks an attested message against the request. It
// proves that a mint is allowed, not that there was one.
func (k *Keeper) ConfirmAttestation(ctx sdk.Context, msg *types.MsgConfirmAttestation) error {
	j, a, err := k.cctpJob(ctx, msg.Request)
	if err != nil {
		return err
	}
	if len(msg.Message) > cctp.MaxLength {
		return errorsmod.Wrapf(pledgeway.ErrLimit, "a message has at most %d bytes", cctp.MaxLength)
	}
	if err := a.CheckAttestation(ctx, msg.Message, msg.Attestation); err != nil {
		return err
	}
	digest := cctp.Hash(msg.Message)
	if old := j.cctp.Attestation; old != nil {
		if bytes.Equal(old.MessageHash, digest) {
			return nil
		}
		return conflict(j, "message")
	}
	if j.cctp.State != types.LegState_LEG_STATE_BURNED {
		return outOfTurn(j, "burn")
	}
	m, err := cctp.Decode(msg.Message)
	if err != nil {
		return evidence("%s", err)
	}
	if err := j.matches(m); err != nil {
		return err
	}
	if booked, err := k.Evidence.Has(ctx, types.MintEvidence(types.MintID(m.SourceDomain, m.Nonce[:]))); err != nil {
		return err
	} else if booked {
		return errorsmod.Wrap(pledgeway.ErrConflict, "the account's owner has booked the mint of this message")
	}
	return atomic(ctx, func(ctx sdk.Context) error {
		j.cctp.Attestation = &types.Attestation{MessageHash: digest, Nonce: m.Nonce[:], Fee: m.Fee, Finality: m.Finality}
		return k.advance(ctx, j, types.LegState_LEG_STATE_ATTESTED, types.MessageEvidence(m.SourceDomain, m.Nonce[:]))
	})
}

// matches checks that a message carries out the terms of the request.
func (j job) matches(m cctp.Message) error {
	c, t := j.config.Cctp, j.request.Terms
	switch {
	case m.SourceDomain != c.SourceDomain || m.DestinationDomain != c.DestinationDomain:
		return evidence("the message goes from domain %d to %d", m.SourceDomain, m.DestinationDomain)
	case !bytes.Equal(m.BurnToken[:], c.BurnToken):
		return evidence("the message burns token %x", m.BurnToken)
	case m.MintRecipient != cctp.Word(types.AccountAddress(j.account.Id)):
		return evidence("the message mints to %x, not to account %s", m.MintRecipient, j.account.Id)
	case !m.Amount.Equal(t.AmountIn):
		return evidence("the message burns %s, not %s", m.Amount, t.AmountIn)
	case m.Fee.GT(t.MaxFee):
		return evidence("the fee of %s is over %s", m.Fee, t.MaxFee)
	case m.Finality < c.MinFinality:
		return evidence("the message was attested at finality %d, below %d", m.Finality, c.MinFinality)
	case !bytes.Equal(m.Hook, j.request.Commitment):
		return evidence("the message is not for the terms of request %s", t.Request)
	}
	return nil
}

func evidence(format string, args ...any) error {
	return errorsmod.Wrapf(pledgeway.ErrEvidence, format, args...)
}

// ConfirmMint matches a finalized mint with the request it was made for. Only
// this lets the ICS-20 leg start.
func (k *Keeper) ConfirmMint(ctx sdk.Context, msg *types.MsgConfirmMint) error {
	j, a, err := k.cctpJob(ctx, msg.Request)
	if err != nil {
		return err
	}
	if j.cctp.Mint != "" {
		if j.cctp.Mint == msg.Mint {
			return nil
		}
		return conflict(j, "mint")
	}
	if j.cctp.State != types.LegState_LEG_STATE_ATTESTED {
		return outOfTurn(j, "attestation")
	}
	mint, err := a.FinalizedMint(ctx, msg.Mint)
	if err != nil {
		return err
	}
	r, attested := j.request, j.cctp.Attestation
	switch {
	case mint.Recipient != j.account.Address:
		return evidence("mint %s went to %s, not to account %s", mint.Id, mint.Recipient, j.account.Id)
	case !bytes.Equal(mint.MessageHash, attested.MessageHash):
		return evidence("mint %s was made for another message", mint.Id)
	case mint.DestinationDomain != j.config.Cctp.DestinationDomain || mint.Denom != r.Denom || !mint.Amount.Equal(r.Terms.AmountIn.Sub(attested.Fee)):
		return evidence("mint %s is %s%s on domain %d", mint.Id, mint.Amount, mint.Denom, mint.DestinationDomain)
	}
	return atomic(ctx, func(ctx sdk.Context) error {
		l, err := k.getLedger(ctx, r.Account, r.Denom)
		if err != nil {
			return err
		}
		if err := k.match(ctx, mint); err != nil {
			return err
		}
		id := types.MintEvidence(mint.Id)
		r.Held, l.Held = mint.Amount, l.Held.Add(mint.Amount)
		if err := k.move(ctx, &l, types.Movement{
			Kind: types.MovementKind_MOVEMENT_KIND_MINT, Amount: mint.Amount, Request: r.Terms.Request, Evidence: id,
		}); err != nil {
			return err
		}
		r.State = types.RequestState_REQUEST_STATE_READY
		if err := k.Requests.Set(ctx, r.Terms.Request, r); err != nil {
			return err
		}
		j.cctp.Mint, j.cctp.Holder, j.ibc.Holder = mint.Id, types.Holder_HOLDER_INTERMEDIATE, types.Holder_HOLDER_INTERMEDIATE
		if err := k.setLeg(ctx, j.ibc); err != nil {
			return err
		}
		return k.advance(ctx, j, types.LegState_LEG_STATE_CONFIRMED, id)
	})
}

// BookMint credits a mint that no request can claim, such as one that a
// stranger sent. It uses the evidence that ConfirmMint would use, so one mint
// can never be credited by both.
func (k *Keeper) BookMint(ctx sdk.Context, msg *types.MsgBookMint) (*types.MsgBookMintResponse, error) {
	account, err := k.GetAccount(ctx, msg.Account)
	if err != nil {
		return nil, err
	}
	if msg.Owner != account.Owner {
		return nil, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%.80q does not own account %s", msg.Owner, account.Id)
	}
	if len(msg.Message) > cctp.MaxLength {
		return nil, errorsmod.Wrapf(pledgeway.ErrLimit, "a message has at most %d bytes", cctp.MaxLength)
	}
	res := new(types.MsgBookMintResponse)
	return res, atomic(ctx, func(ctx sdk.Context) error {
		return k.Operations.Once(ctx, msg.Owner, msg.OperationId, msg, res, func() error {
			mint, err := k.unclaimed(ctx, account, msg)
			if err != nil {
				return err
			}
			l, err := k.getLedger(ctx, account.Id, mint.Denom)
			if err != nil {
				return err
			}
			id := types.MintEvidence(mint.Id)
			if err := k.use(ctx, id, types.BookedBy(account.Id)); err != nil {
				return err
			}
			if err := k.match(ctx, mint); err != nil {
				return err
			}
			if err := k.move(ctx, &l, types.Movement{Kind: types.MovementKind_MOVEMENT_KIND_UNCLAIMED_MINT, Amount: mint.Amount, Evidence: id}); err != nil {
				return err
			}
			res.Movement = l.Movements
			emit(ctx, types.EventMintBooked, account.Id,
				sdk.NewAttribute(types.AttributeOperationID, msg.OperationId),
				sdk.NewAttribute(types.AttributeDenom, mint.Denom),
				sdk.NewAttribute(types.AttributeAmount, mint.Amount.String()),
				sdk.NewAttribute(types.AttributeSimulated, strconv.FormatBool(mint.Simulated)),
				sdk.NewAttribute(types.AttributeEvidence, id))
			return nil
		})
	})
}

// unclaimed returns a mint to the account that no request can confirm. While
// one still could, however late, the money is its applicant's.
func (k *Keeper) unclaimed(ctx sdk.Context, account types.Account, msg *types.MsgBookMint) (types.Mint, error) {
	fail := func(err error) (types.Mint, error) { return types.Mint{}, err }
	a, err := k.adapter(msg.Adapter)
	if err != nil {
		return fail(err)
	}
	mint, err := a.FinalizedMint(ctx, msg.Mint)
	if err != nil {
		return fail(err)
	}
	switch {
	case mint.Recipient != account.Address:
		return fail(evidence("mint %s went to %s, not to account %s", mint.Id, mint.Recipient, account.Id))
	case !bytes.Equal(cctp.Hash(msg.Message), mint.MessageHash):
		return fail(evidence("mint %s was made for another message", mint.Id))
	}
	claimed := func(request string) (types.Mint, error) {
		return fail(errorsmod.Wrapf(pledgeway.ErrState, "mint %s is for request %s", mint.Id, request))
	}
	by, err := k.Evidence.Get(ctx, types.MessageEvidence(mint.SourceDomain, mint.Nonce))
	if err == nil {
		return claimed(by)
	} else if !errors.Is(err, collections.ErrNotFound) {
		return fail(err)
	}
	m, err := cctp.Decode(msg.Message)
	if err != nil {
		return fail(evidence("%s", err))
	}
	id, err := k.Commitments.Get(ctx, m.Hook)
	if errors.Is(err, collections.ErrNotFound) {
		return mint, nil
	} else if err != nil {
		return fail(err)
	}
	j, err := k.load(ctx, id)
	if err != nil {
		return fail(err)
	}
	if j.cctp != nil && j.cctp.Attestation == nil && j.matches(m) == nil {
		return claimed(id)
	}
	return mint, nil
}
