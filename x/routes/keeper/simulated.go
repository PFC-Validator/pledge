package keeper

import (
	"encoding/hex"
	"strconv"

	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/routes/cctp"
	"github.com/terra-money/core/v2/x/routes/types"
)

// SimulatedCCTP stands in for CCTP on a test network. No issuer is involved:
// a burn is whatever the route's observer reports, and a mint pays out of an
// account that somebody has funded. The attesters' signatures are checked as
// the real contracts check them, against test keys from the parameters.
type SimulatedCCTP struct{ k *Keeper }

// SimulatedCCTP returns the simulation for EnableCCTP.
func (k *Keeper) SimulatedCCTP() SimulatedCCTP { return SimulatedCCTP{k} }

var _ CCTP = SimulatedCCTP{}

func (SimulatedCCTP) Name() string    { return types.SimulatedAdapter }
func (SimulatedCCTP) Simulated() bool { return true }
func (SimulatedCCTP) Description() string {
	return "SIMULATED: a trusted observer reports burns, test keys attest, and mints are paid from a funded local account"
}

// CheckBurn trusts the observer that the route names.
func (SimulatedCCTP) CheckBurn(_ sdk.Context, config types.CCTPConfig, reporter string, _ types.Burn) error {
	if reporter != config.BurnObserver {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%.80q is not the route's burn observer", reporter)
	}
	return nil
}

func (s SimulatedCCTP) config(ctx sdk.Context) (types.SimulatedCCTP, error) {
	params, err := s.k.Params.Get(ctx)
	if err != nil {
		return types.SimulatedCCTP{}, err
	}
	if params.SimulatedCctp == nil {
		return types.SimulatedCCTP{}, errorsmod.Wrap(pledgeway.ErrNotAllowed, "the simulated CCTP is not set up")
	}
	return *params.SimulatedCctp, nil
}

func (s SimulatedCCTP) CheckAttestation(ctx sdk.Context, message, attestation []byte) error {
	c, err := s.config(ctx)
	if err != nil {
		return err
	}
	if err := cctp.Verify(message, attestation, c.Attesters, c.Threshold); err != nil {
		return evidence("%s", err)
	}
	return nil
}

// FinalizedMint returns a mint of an earlier, and so committed, block.
func (s SimulatedCCTP) FinalizedMint(ctx sdk.Context, id string) (types.Mint, error) {
	m, err := s.k.SimulatedMints.Get(ctx, id)
	if err != nil {
		return m, found(err, "mint", id)
	}
	if m.Height >= ctx.BlockHeight() {
		return types.Mint{}, errorsmod.Wrapf(pledgeway.ErrState, "mint %s is not final before the next block", id)
	}
	return m, nil
}

// SimulateMint does what the CCTP contract of this domain would do with an
// attested message: pay its recipient once.
func (k *Keeper) SimulateMint(ctx sdk.Context, msg *types.MsgSimulateMint) (types.Mint, error) {
	fail := func(err error) (types.Mint, error) { return types.Mint{}, err }
	signer, err := pledgeway.Address("signer", msg.Signer)
	if err != nil {
		return fail(err)
	}
	a, err := k.adapter(types.SimulatedAdapter)
	if err != nil {
		return fail(err)
	}
	if len(msg.Message) > cctp.MaxLength {
		return fail(errorsmod.Wrapf(pledgeway.ErrLimit, "a message has at most %d bytes", cctp.MaxLength))
	}
	if err := a.CheckAttestation(ctx, msg.Message, msg.Attestation); err != nil {
		return fail(err)
	}
	m, err := cctp.Decode(msg.Message)
	if err != nil {
		return fail(evidence("%s", err))
	}
	c, err := k.SimulatedCCTP().config(ctx)
	if err != nil {
		return fail(err)
	}
	denom := ""
	for _, t := range c.Tokens {
		if t.SourceDomain == m.SourceDomain && [32]byte(t.BurnToken) == m.BurnToken {
			denom = t.Denom
		}
	}
	switch {
	case m.DestinationDomain != c.Domain:
		return fail(evidence("the message is for domain %d, not %d", m.DestinationDomain, c.Domain))
	case denom == "":
		return fail(evidence("token %x of domain %d has no denom here", m.BurnToken, m.SourceDomain))
	case m.DestinationCaller != [32]byte{} && m.DestinationCaller != cctp.Word(signer):
		return fail(errorsmod.Wrapf(pledgeway.ErrUnauthorized, "only %x may use the message", m.DestinationCaller))
	case m.ExpirationBlock.IsPositive() && m.ExpirationBlock.LTE(sdkmath.NewInt(ctx.BlockHeight())):
		return fail(errorsmod.Wrap(pledgeway.ErrExpired, "the message"))
	case m.Fee.GT(m.MaxFee) || m.Fee.GTE(m.Amount):
		return fail(evidence("the fee of %s is over what the burn allows", m.Fee))
	}
	mint := types.Mint{
		Id: types.MintID(m.SourceDomain, m.Nonce[:]), Adapter: a.Name(), Simulated: a.Simulated(),
		SourceDomain: m.SourceDomain, DestinationDomain: m.DestinationDomain, Nonce: m.Nonce[:], MessageHash: cctp.Hash(msg.Message),
		Recipient: recipient(m.MintRecipient).String(), Denom: denom, Amount: m.Amount.Sub(m.Fee), Height: ctx.BlockHeight(),
	}
	if err := types.ValidateAmount(mint.Amount); err != nil {
		return fail(err)
	}
	if has, err := k.SimulatedMints.Has(ctx, mint.Id); err != nil {
		return fail(err)
	} else if has {
		return fail(errorsmod.Wrapf(pledgeway.ErrConflict, "nonce %s was used", hex.EncodeToString(m.Nonce[:])))
	}
	return mint, atomic(ctx, func(ctx sdk.Context) error {
		if err := k.SimulatedMints.Set(ctx, mint.Id, mint); err != nil {
			return err
		}
		if err := k.announce(ctx, mint); err != nil {
			return err
		}
		emit(ctx, types.EventSimulatedMint, mint.Id,
			sdk.NewAttribute(types.AttributeSimulated, strconv.FormatBool(true)),
			sdk.NewAttribute(types.AttributeRecipient, mint.Recipient),
			sdk.NewAttribute(types.AttributeDenom, mint.Denom),
			sdk.NewAttribute(types.AttributeAmount, mint.Amount.String()))
		return k.pay(ctx, types.SimulatedSupply(), recipient(m.MintRecipient), sdk.Coin{Denom: denom, Amount: mint.Amount})
	})
}

// recipient reads a mint recipient: a 20-byte address if it is padded as one,
// and otherwise all 32 bytes.
func recipient(w [32]byte) sdk.AccAddress {
	if [12]byte(w[:12]) == [12]byte{} {
		return sdk.AccAddress(w[12:])
	}
	return sdk.AccAddress(w[:])
}
