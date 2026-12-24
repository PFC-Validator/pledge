package keeper

import (
	"bytes"

	"cosmossdk.io/core/comet"
	errorsmod "cosmossdk.io/errors"
	abci "github.com/cometbft/cometbft/abci/types"
	cryptoenc "github.com/cometbft/cometbft/crypto/encoding"
	"github.com/cometbft/cometbft/libs/protoio"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/voteext/types"
)

// carries reports whether the block at the context's height can carry
// extensions. The first ones are signed at the enable height, so the block
// after it is the first to carry any.
func carries(ctx sdk.Context) bool {
	params := ctx.ConsensusParams().Abci
	return params != nil && params.VoteExtensionsEnableHeight > 0 &&
		ctx.HeaderInfo().Height > params.VoteExtensionsEnableHeight
}

// collect puts the proposer's view of the last commit into a transaction. It
// leaves out what the other validators would refuse, so that one bad
// extension costs only its sender's part. An oversized one can get this far:
// CometBFT does not ask the application about a precommit that arrives after
// its block was decided.
func (k *Keeper) collect(ctx sdk.Context, last abci.ExtendedCommitInfo) ([]byte, error) {
	c := types.CommittedExtensions{
		Version: types.CommittedVersion, Height: ctx.HeaderInfo().Height - 1,
		Votes: make([]types.CommittedExtension, len(last.Votes)),
	}
	for i, v := range last.Votes {
		if v.BlockIdFlag != cmtproto.BlockIDFlagCommit {
			continue
		}
		e := types.CommittedExtension{Extension: v.VoteExtension, Signature: v.ExtensionSignature}
		if err := k.verifyExtension(ctx, v.Validator.Address, last.Round, e); err != nil {
			ctx.Logger().Info("leaving out a vote extension", "validator", sdk.ConsAddress(v.Validator.Address).String(), "err", err)
			continue
		}
		c.Votes[i] = e
	}
	return types.EncodeCommitted(c)
}

// verify checks an injected transaction against the last commit. CometBFT
// verified that commit against the validator set of the previous height, so
// its addresses and powers are the right ones even when this block already
// has another set.
func (k *Keeper) verify(ctx sdk.Context, tx []byte) (types.CommittedExtensions, error) {
	last := ctx.CometInfo().GetLastCommit()
	c, err := types.DecodeCommitted(tx, last.Votes().Len())
	if err != nil {
		return c, err
	}
	if height := ctx.HeaderInfo().Height - 1; c.Height != height {
		return c, errorsmod.Wrapf(pledgeway.ErrState, "the extensions are from height %d instead of %d", c.Height, height)
	}
	for i, e := range c.Votes {
		if len(e.Extension) == 0 && len(e.Signature) == 0 {
			continue
		}
		v := last.Votes().Get(i)
		if v.GetBlockIDFlag() != comet.BlockIDFlagCommit {
			return c, errorsmod.Wrapf(pledgeway.ErrState, "vote %d has an extension without a vote for the block", i)
		}
		if err := k.verifyExtension(ctx, v.Validator().Address(), last.Round(), e); err != nil {
			return c, err
		}
	}
	return c, nil
}

// verifyExtension checks one extension of the previous height. The signature
// covers the chain ID, the height and the round.
func (k *Keeper) verifyExtension(ctx sdk.Context, validator []byte, round int32, e types.CommittedExtension) error {
	if len(e.Extension) > types.MaxExtensionBytes {
		return errorsmod.Wrapf(pledgeway.ErrLimit, "a vote extension of %d bytes is over %d", len(e.Extension), types.MaxExtensionBytes)
	}
	proto, err := k.validators.GetPubKeyByConsAddr(ctx, validator)
	if err != nil {
		return err
	}
	key, err := cryptoenc.PubKeyFromProto(proto)
	if err != nil {
		return err
	}
	// A validator that changed its key would otherwise be checked with the
	// wrong one.
	if !bytes.Equal(key.Address(), validator) {
		return errorsmod.Wrapf(pledgeway.ErrState, "the consensus key of %X is not known", validator)
	}
	info := ctx.HeaderInfo()
	signed, err := protoio.MarshalDelimited(&cmtproto.CanonicalVoteExtension{
		Extension: e.Extension, Height: info.Height - 1, Round: int64(round), ChainId: info.ChainID,
	})
	if err != nil {
		return err
	}
	if !key.VerifySignature(signed, e.Signature) {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "the extension of %X has a wrong signature", validator)
	}
	return nil
}
