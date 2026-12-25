package types

import (
	errorsmod "cosmossdk.io/errors"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/randomness/beacon"
)

// DecodeSlot decodes one validator's shares. It checks sizes and order, which
// is cheap, and no signature.
func DecodeSlot(b []byte) ([]Share, error) {
	var s BeaconSlot
	if len(b) > MaxSlotBytes {
		return nil, errorsmod.Wrapf(pledgeway.ErrLimit, "a randomness slot of %d bytes is over %d", len(b), MaxSlotBytes)
	}
	if err := pledgeway.DecodeCanonical(b, &s); err != nil {
		return nil, err
	}
	if len(s.Shares) > MaxSharesPerSlot {
		return nil, errorsmod.Wrapf(pledgeway.ErrLimit, "a randomness slot has at most %d shares", MaxSharesPerSlot)
	}
	for i, share := range s.Shares {
		if len(share.Signature) != beacon.SignatureSize {
			return nil, invalid("a share has %d bytes, not %d", beacon.SignatureSize, len(share.Signature))
		}
		if i > 0 && !before(s.Shares[i-1].Epoch, s.Shares[i-1].Round, share.Epoch, share.Round) {
			return nil, invalid("the shares are repeated or out of order")
		}
	}
	return s.Shares, nil
}

func before(epochA, roundA, epochB, roundB uint64) bool {
	return epochA < epochB || epochA == epochB && roundA < roundB
}
