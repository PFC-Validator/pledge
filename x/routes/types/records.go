package types

import (
	"encoding/hex"
	"fmt"
	"regexp"
	"slices"
	"unicode/utf8"

	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/bech32"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	transfertypes "github.com/cosmos/ibc-go/v11/modules/apps/transfer/types"
	channeltypes "github.com/cosmos/ibc-go/v11/modules/core/04-channel/types"

	"github.com/terra-money/core/v2/x/pledgeway"
)

func invalid(format string, args ...any) error {
	return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, format, args...)
}

// ValidateAmount checks that an amount is positive and within bounds.
func ValidateAmount(amount sdkmath.Int) error {
	if amount.IsNil() || !amount.IsPositive() || amount.GT(MaxAmount) {
		return invalid("an amount must be positive and at most 2^128")
	}
	return nil
}

// ValidateText checks a note or a reference.
func ValidateText(field, text string, required bool) error {
	if len(text) > MaxTextLength {
		return errorsmod.Wrapf(pledgeway.ErrLimit, "%s has at most %d bytes", field, MaxTextLength)
	}
	if !utf8.ValidString(text) || required && text == "" {
		return invalid("%s must be UTF-8 text", field)
	}
	return nil
}

// validateList checks the length and each entry, and refuses repetitions.
func validateList(field string, list []string, limits Params, check func(string) error) error {
	if len(list) > int(limits.MaxListLength) {
		return errorsmod.Wrapf(pledgeway.ErrLimit, "%s has at most %d entries", field, limits.MaxListLength)
	}
	for i, s := range list {
		if err := check(s); err != nil {
			return errorsmod.Wrap(err, field)
		}
		if slices.Contains(list[:i], s) {
			return invalid("%s lists %s twice", field, s)
		}
	}
	return nil
}

func isAddress(field string) func(string) error {
	return func(s string) error { _, err := pledgeway.Address(field, s); return err }
}

// Validate checks an account's terms against the limits.
func (a Account) Validate(limits Params) error {
	if _, err := pledgeway.Address("owner", a.Owner); err != nil {
		return err
	}
	if _, _, err := pledgeway.ParseRef(a.Id, limits.MaxIdLength); err != nil {
		return err
	}
	if a.Address != AccountAddress(a.Id).String() {
		return invalid("account %s has another address", a.Id)
	}
	if len(a.Denoms) == 0 {
		return invalid("account %s holds no denom", a.Id)
	}
	if a.Recovery != "" {
		if _, err := pledgeway.Address("recovery", a.Recovery); err != nil {
			return err
		}
		if a.Recovery == a.Address {
			return invalid("account %s cannot be its own recovery destination", a.Id)
		}
	}
	return validateList("denoms", a.Denoms, limits, sdk.ValidateDenom)
}

// SameTerms reports whether two accounts were created with the same terms.
func (a Account) SameTerms(o Account) bool {
	return a.Id == o.Id && a.Owner == o.Owner && a.Recovery == o.Recovery && slices.Equal(a.Denoms, o.Denoms)
}

var prefixPattern = regexp.MustCompile(`^[a-z][a-z0-9]{0,31}$`)

// Validate checks a configuration by itself. What it says about the channel,
// the trace and the account is checked against state elsewhere.
func (c RouteConfig) Validate(limits Params) error {
	if _, _, err := pledgeway.ParseRef(c.Account, limits.MaxIdLength); err != nil {
		return err
	}
	if err := sdk.ValidateDenom(c.Denom); err != nil {
		return invalid("%v", err)
	}
	if len(c.Trace) > MaxTraceLength || len(c.DestinationTrace) > MaxTraceLength {
		return errorsmod.Wrapf(pledgeway.ErrLimit, "a trace has at most %d bytes", MaxTraceLength)
	}
	trace := transfertypes.ExtractDenomFromPath(c.Trace)
	if err := trace.Validate(); err != nil {
		return err
	}
	if trace.IBCDenom() != c.Denom {
		return invalid("trace %s is %s here, not %s", c.Trace, trace.IBCDenom(), c.Denom)
	}
	if err := ValidateAmount(c.MaxAmount); err != nil {
		return errorsmod.Wrap(err, "max_amount")
	}
	if err := c.Closes.Validate(); err != nil {
		return err
	}
	if err := c.Ibc.validate(); err != nil {
		return err
	}
	if want := c.Ibc.Arrives(trace).Path(); c.DestinationTrace != want {
		return invalid("%s arrives as %s, not as %s", c.Trace, want, c.DestinationTrace)
	}
	if c.Cctp != nil {
		if err := c.Cctp.validate(limits); err != nil {
			return err
		}
	}
	return validateList("operators", c.Operators, limits, isAddress("operator"))
}

func (c IBCConfig) validate() error {
	for _, channel := range []string{c.Channel, c.CounterpartyChannel} {
		if !channeltypes.IsValidChannelID(channel) {
			return invalid("%.80q is not a channel ID", channel)
		}
	}
	if err := pledgeway.ValidateID(c.CounterpartyChainId, 50); err != nil {
		return errorsmod.Wrap(err, "counterparty_chain_id")
	}
	if !prefixPattern.MatchString(c.ReceiverPrefix) {
		return invalid("%.80q is not an address prefix", c.ReceiverPrefix)
	}
	if c.TimeoutSeconds < MinTimeoutSeconds || c.TimeoutSeconds > MaxTimeoutSeconds {
		return invalid("a packet's timeout must be %d to %d seconds", MinTimeoutSeconds, MaxTimeoutSeconds)
	}
	return nil
}

// Arrives returns the denom that a token has on the destination. A token that
// goes back where it came from loses a hop, and any other gains one.
func (c IBCConfig) Arrives(d transfertypes.Denom) transfertypes.Denom {
	if d.HasPrefix(transfertypes.PortID, c.Channel) {
		return transfertypes.NewDenom(d.Base, d.Trace[1:]...)
	}
	return transfertypes.NewDenom(d.Base, append([]transfertypes.Hop{transfertypes.NewHop(transfertypes.PortID, c.CounterpartyChannel)}, d.Trace...)...)
}

// DestinationDenom is the asset as the beneficiary holds it.
func (c RouteConfig) DestinationDenom() string {
	return transfertypes.ExtractDenomFromPath(c.DestinationTrace).IBCDenom()
}

// PacketHash is the hash of the only packet data that the terms allow.
func (c RouteConfig) PacketHash(t Terms) []byte {
	return pledgeway.Hash(transfertypes.NewFungibleTokenPacketData(
		c.Trace, t.AmountOut.String(), AccountAddress(c.Account).String(), t.Beneficiary, "").GetBytes())
}

func (c CCTPConfig) validate(limits Params) error {
	if err := pledgeway.ValidateID(c.Adapter, limits.MaxIdLength); err != nil {
		return errorsmod.Wrap(err, "adapter")
	}
	if c.SourceDomain == c.DestinationDomain {
		return invalid("a CCTP leg needs two domains")
	}
	if len(c.BurnToken) != WordLength {
		return invalid("a burn token has %d bytes", WordLength)
	}
	if c.MinFinality == 0 {
		return invalid("a CCTP leg needs a finality threshold")
	}
	_, err := pledgeway.Address("burn_observer", c.BurnObserver)
	return err
}

// Validate checks the terms by themselves.
func (t Terms) Validate(limits Params) error {
	namespace, _, err := pledgeway.ParseRef(t.Request, limits.MaxIdLength)
	if err != nil {
		return err
	}
	if _, _, err := pledgeway.ParseRef(t.Route, limits.MaxIdLength); err != nil {
		return err
	}
	if namespace != pledgeway.Namespace(t.Route) {
		return invalid("request %s must be in the namespace of route %s", t.Request, t.Route)
	}
	if t.RouteVersion == 0 {
		return invalid("the terms must name a route version")
	}
	if _, err := pledgeway.Address("applicant", t.Applicant); err != nil {
		return err
	}
	for _, a := range []sdkmath.Int{t.AmountIn, t.AmountOut} {
		if err := ValidateAmount(a); err != nil {
			return err
		}
	}
	if t.MaxFee.IsNil() || t.MaxFee.IsNegative() || t.MaxFee.GT(MaxAmount) {
		return invalid("max_fee must be zero or more and at most 2^128")
	}
	if t.AmountOut.Add(t.MaxFee).GT(t.AmountIn) {
		return invalid("%s with a fee of up to %s cannot pay for %s", t.AmountIn, t.MaxFee, t.AmountOut)
	}
	if len(t.Beneficiary) > MaxAddressLength {
		return errorsmod.Wrapf(pledgeway.ErrLimit, "a beneficiary has at most %d characters", MaxAddressLength)
	}
	return t.Deadline.Validate()
}

// Commitment binds the terms to one chain.
func (t Terms) Commitment(chainID string) ([]byte, error) {
	b, err := pledgeway.SigningBytes(pledgeway.RouteDomain, &TermsBinding{ChainId: chainID, Terms: t})
	if err != nil {
		return nil, err
	}
	return pledgeway.Hash(b), nil
}

// Remote decodes an address on a chain with this prefix. It must have the
// canonical spelling, so that one account has one name.
func (c IBCConfig) Remote(address string) (sdk.AccAddress, error) {
	prefix, b, err := bech32.DecodeAndConvert(address)
	if err != nil {
		return nil, errorsmod.Wrapf(sdkerrors.ErrInvalidAddress, "beneficiary: %v", err)
	}
	if prefix != c.ReceiverPrefix {
		return nil, errorsmod.Wrapf(sdkerrors.ErrInvalidAddress, "the beneficiary's address must start with %s", c.ReceiverPrefix)
	}
	if err := sdk.VerifyAddressFormat(b); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidAddress, err.Error())
	}
	if canonical, err := bech32.ConvertAndEncode(prefix, b); err != nil || canonical != address {
		return nil, errorsmod.Wrapf(sdkerrors.ErrInvalidAddress, "the beneficiary must be written as %s", canonical)
	}
	return b, nil
}

// Validate checks a reported burn.
func (b Burn) Validate() error {
	if b.SourceHeight == 0 {
		return invalid("a burn has a height on its source")
	}
	return pledgeway.ValidateID(b.SourceTx, MaxAddressLength)
}

// Evidence IDs. Each kind has its own prefix, so that one can never stand in
// for another.
func BurnEvidence(domain uint32, b Burn) string {
	return fmt.Sprintf("cctp-burn/%d/%s/%d", domain, b.SourceTx, b.LogIndex)
}

func MessageEvidence(domain uint32, nonce []byte) string {
	return fmt.Sprintf("cctp-message/%s", MintID(domain, nonce))
}

// BookedBy stands for the request in the evidence of a booked mint. No
// request ID has two slashes.
func BookedBy(account string) string { return "account/" + account }

func MintEvidence(id string) string { return "cctp-mint/" + id }

func PacketEvidence(channel string, sequence uint64, outcome string) string {
	return fmt.Sprintf("ibc/%s/%d/%s", channel, sequence, outcome)
}

func BankEvidence(request string) string { return "bank/" + request }

func UnsentEvidence(request string) string { return "unsent/" + request }

func SendEvidence(channel, request string) string { return fmt.Sprintf("ibc/%s/%s", channel, request) }

// MintID names the only mint a message can have.
func MintID(domain uint32, nonce []byte) string {
	return fmt.Sprintf("%d-%s", domain, hex.EncodeToString(nonce))
}

// NewLedger is the ledger of an asset the module has not moved yet.
func NewLedger(account, denom string, opening sdkmath.Int) Ledger {
	zero := sdkmath.ZeroInt()
	return Ledger{Account: account, Denom: denom, Opening: opening, Credited: zero, Debited: zero, Held: zero, InFlight: zero}
}

// Expected is what the account should have.
func (l Ledger) Expected() sdkmath.Int { return l.Opening.Add(l.Credited).Sub(l.Debited) }

// Missing is how much less than expected the account had.
func (s Sample) Missing() sdkmath.Int {
	return sdkmath.MaxInt(s.Expected.Sub(s.Balance), sdkmath.ZeroInt())
}

// Unexplained is how much more than expected the account had.
func (s Sample) Unexplained() sdkmath.Int {
	return sdkmath.MaxInt(s.Balance.Sub(s.Expected), sdkmath.ZeroInt())
}

// Ended reports whether the request has its receipt.
func (r Request) Ended() bool {
	return r.State == RequestState_REQUEST_STATE_DELIVERED || r.State == RequestState_REQUEST_STATE_RECOVERED
}

// Open reports whether the incident pauses spending.
func (i Incident) Open() bool { return i.State == IncidentState_INCIDENT_STATE_OPEN }

// Credit reports whether the movement brought money in.
func (m Movement) Credit() bool {
	switch m.Kind {
	case MovementKind_MOVEMENT_KIND_DEPOSIT, MovementKind_MOVEMENT_KIND_MINT, MovementKind_MOVEMENT_KIND_REFUND, MovementKind_MOVEMENT_KIND_CORRECTION_CREDIT,
		MovementKind_MOVEMENT_KIND_UNCLAIMED_MINT:
		return true
	default:
		return false
	}
}

// Correction reports whether the movement had no request.
func (m Movement) Correction() bool {
	return m.Kind == MovementKind_MOVEMENT_KIND_CORRECTION_CREDIT || m.Kind == MovementKind_MOVEMENT_KIND_CORRECTION_DEBIT
}
