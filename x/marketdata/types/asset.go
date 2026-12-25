package types

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/pledgeway"
)

// AssetID is the hash of what an asset is on its chain.
func AssetID(chain string, kind AssetKind, reference string) string {
	// No part can contain a zero byte.
	return pledgeway.HashHex(fmt.Appendf(nil, "%s\x00%s\x00%d\x00%s", pledgeway.AssetDomain, chain, kind, reference))
}

// Bind returns the binding of a description. A client computes it from what
// it believes the asset to be, so a wrong trace, contract or number of
// decimals makes another digest.
func (a Asset) Bind() (AssetBinding, error) {
	id := AssetID(a.ChainId, a.Kind, a.Reference)
	version := a.Version
	a.Id, a.Height = id, 0
	b, err := pledgeway.SigningBytes(pledgeway.AssetDomain, &a)
	if err != nil {
		return AssetBinding{}, err
	}
	return AssetBinding{Id: id, Version: version, Digest: pledgeway.Hash(b)}, nil
}

// Check returns a Terminal error unless the binding means this description.
func (b AssetBinding) Check(a Asset) error {
	want, err := a.Bind()
	if err != nil {
		return err
	}
	if b.Id != want.Id || b.Version != want.Version || !bytes.Equal(b.Digest, want.Digest) {
		return pledgeway.Terminal(errorsmod.Wrapf(pledgeway.ErrEvidence, "the signed description of asset %.64q is not the registered one", b.Id))
	}
	return nil
}

func text(field, s string) error {
	if len(s) > MaxText || !utf8.ValidString(s) || strings.ContainsFunc(s, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return invalid("%s has at most %d printable bytes", field, MaxText)
	}
	return nil
}

// Validate checks a description.
func (a Asset) Validate() error {
	for _, f := range []struct{ name, value string }{
		{"chain_id", a.ChainId}, {"reference", a.Reference}, {"symbol", a.Symbol}, {"name", a.Name},
		{"ibc_path", a.Origin.IbcPath}, {"base_denom", a.Origin.BaseDenom}, {"origin chain", a.Origin.ChainId},
		{"mint_authority", a.Origin.MintAuthority}, {"redemption_authority", a.Origin.RedemptionAuthority},
	} {
		if err := text(f.name, f.value); err != nil {
			return err
		}
	}
	if a.Reference == "" || a.Symbol == "" || a.Decimals > MaxDecimals || a.Version == 0 || a.Height < 0 {
		return invalid("an asset needs a reference, a symbol, a version and at most %d decimals", MaxDecimals)
	}
	if a.Id != AssetID(a.ChainId, a.Kind, a.Reference) {
		return invalid("the ID of %.80q is not the hash of its reference", a.Reference)
	}
	switch a.Kind {
	case AssetKind_ASSET_KIND_BANK:
		if err := sdk.ValidateDenom(a.Reference); err != nil {
			return invalid("%v", err)
		}
	case AssetKind_ASSET_KIND_CONTRACT:
		if strings.ContainsFunc(a.Reference, unicode.IsSpace) {
			return invalid("%.80q is not a contract address", a.Reference)
		}
	case AssetKind_ASSET_KIND_UNIT:
	default:
		return invalid("unknown kind of asset %d", a.Kind)
	}
	if (a.ChainId == "") != (a.Kind == AssetKind_ASSET_KIND_UNIT) {
		return invalid("an asset has a chain, and a unit has none")
	}
	if err := a.Origin.check(a.Kind, a.Reference); err != nil {
		return err
	}
	if len(a.Claims) > MaxClaims {
		return invalid("an asset has at most %d claims", MaxClaims)
	}
	for _, c := range a.Claims {
		if err := pledgeway.ValidateID(c.Kind, MaxIDLength); err != nil {
			return err
		}
		if err := text("statement", c.Statement); err != nil {
			return err
		}
		if err := text("source", c.Source); err != nil {
			return err
		}
		if c.Statement == "" || c.Source == "" || len(c.Digest) != sha256.Size {
			return invalid("a claim says who makes it, and has the SHA-256 of its document")
		}
	}
	return nil
}

// check makes sure that a voucher denom is the hash of its trace.
func (o Origin) check(kind AssetKind, reference string) error {
	voucher := kind == AssetKind_ASSET_KIND_BANK && strings.HasPrefix(reference, "ibc/")
	if !voucher {
		if o.IbcPath != "" || o.BaseDenom != "" {
			return invalid("%.80q did not arrive over IBC, so it has no trace", reference)
		}
		return nil
	}
	if o.IbcPath == "" || o.BaseDenom == "" || o.ChainId == "" {
		return invalid("%.80q needs its trace and the chain it came from", reference)
	}
	if reference != VoucherDenom(o.IbcPath, o.BaseDenom) {
		return invalid("%.80q is not the hash of %s/%s", reference, o.IbcPath, o.BaseDenom)
	}
	return nil
}

// VoucherDenom is the denom that ICS-20 gives a transferred coin.
func VoucherDenom(path, base string) string {
	h := sha256.Sum256([]byte(path + "/" + base))
	return "ibc/" + strings.ToUpper(hex.EncodeToString(h[:]))
}

// Follows checks the next version of a description.
func (a Asset) Follows(last Asset) error {
	if a.Version != last.Version+1 || a.Decimals != last.Decimals {
		return invalid("version %d of an asset follows %d and keeps the decimals", a.Version, last.Version)
	}
	return nil
}
