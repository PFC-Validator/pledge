// Package receipt proves a payment to someone who trusts neither the service
// that was paid, nor the facilitator, nor the node that answers. The proof
// leads from the stored payment to the application hash of a block, and a
// light client knows which application hashes the chain's validators signed.
package receipt

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/cometbft/cometbft/crypto/merkle"
	cmtbytes "github.com/cometbft/cometbft/libs/bytes"
	cmtcrypto "github.com/cometbft/cometbft/proto/tendermint/crypto"
	rpcclient "github.com/cometbft/cometbft/rpc/client"
	coretypes "github.com/cometbft/cometbft/rpc/core/types"
	cmttypes "github.com/cometbft/cometbft/types"
	"github.com/cosmos/cosmos-sdk/store/v2/rootmulti"

	"github.com/terra-money/core/v2/x/payments/types"
)

// Proof is a payment and what proves it.
type Proof struct {
	// Payment is the stored record.
	Payment []byte `json:"payment"`
	// Height is the block after which the record was read. The next block's
	// header has the application hash it is proven against.
	Height int64               `json:"height"`
	Ops    *cmtcrypto.ProofOps `json:"proof_ops"`
}

// HeaderHeight is the block whose header proves the payment.
func (p Proof) HeaderHeight() int64 { return p.Height + 1 }

// Verify checks the proof against a signed header, using the validators the
// caller trusts for its height.
func (p Proof) Verify(chainID string, header *cmttypes.SignedHeader, validators *cmttypes.ValidatorSet) (types.Payment, error) {
	if header == nil || validators == nil {
		return types.Payment{}, errors.New("a signed header and its validators are required")
	}
	if err := header.ValidateBasic(chainID); err != nil {
		return types.Payment{}, err
	}
	if header.Height != p.HeaderHeight() {
		return types.Payment{}, fmt.Errorf("header %d does not follow height %d", header.Height, p.Height)
	}
	if err := validators.VerifyCommitLight(chainID, header.Commit.BlockID, header.Height, header.Commit); err != nil {
		return types.Payment{}, err
	}
	return p.VerifyAppHash(chainID, header.AppHash)
}

// VerifyAppHash checks the proof against an application hash the caller
// trusts, which is that of the header at HeaderHeight.
func (p Proof) VerifyAppHash(chainID string, appHash []byte) (types.Payment, error) {
	fail := func(err error) (types.Payment, error) { return types.Payment{}, err }
	var payment types.Payment
	if err := payment.Unmarshal(p.Payment); err != nil {
		return fail(err)
	}
	if payment.Charge.ChainId != chainID {
		return fail(fmt.Errorf("the payment is on chain %q", payment.Charge.ChainId))
	}
	if p.Ops == nil || len(appHash) == 0 {
		return fail(errors.New("a proof and an application hash are required"))
	}
	key, err := types.PaymentStoreKey(payment.Charge.Payee, payment.Charge.Id)
	if err != nil {
		return fail(err)
	}
	path := merkle.KeyPath{}.AppendKey([]byte(types.StoreKey), merkle.KeyEncodingURL).AppendKey(key, merkle.KeyEncodingHex)
	if err := rootmulti.DefaultProofRuntime().VerifyValue(p.Ops, appHash, path.String(), p.Payment); err != nil {
		return fail(fmt.Errorf("the proof does not lead to the application hash: %w", err))
	}
	return payment, nil
}

// Node is the part of a node's RPC client that Fetch uses.
type Node interface {
	ABCIQueryWithOptions(ctx context.Context, path string, data cmtbytes.HexBytes, opts rpcclient.ABCIQueryOptions) (*coretypes.ResultABCIQuery, error)
}

// ErrNotPaid means that the node has no payment of the charge.
var ErrNotPaid = errors.New("the charge is not paid")

// Fetch reads a payment and its proof from any node. Nothing in the answer can
// be relied on before it is verified. A height of zero is the latest.
func Fetch(ctx context.Context, node Node, payee, chargeID string, height int64) (Proof, error) {
	key, err := types.PaymentStoreKey(payee, chargeID)
	if err != nil {
		return Proof{}, err
	}
	res, err := node.ABCIQueryWithOptions(ctx, "/store/"+types.StoreKey+"/key", key, rpcclient.ABCIQueryOptions{Height: height, Prove: true})
	if err != nil {
		return Proof{}, err
	}
	if r := res.Response; r.Code != 0 {
		return Proof{}, fmt.Errorf("%s/%d: %s", r.Codespace, r.Code, r.Log)
	} else if len(r.Value) == 0 {
		return Proof{}, ErrNotPaid
	} else {
		return Proof{Payment: r.Value, Height: r.Height, Ops: r.ProofOps}, nil
	}
}

// LightClient is the part of a CometBFT light client that Check uses. It
// follows the validators from a block its user trusts.
type LightClient interface {
	ChainID() string
	VerifyLightBlockAtHeight(ctx context.Context, height int64, now time.Time) (*cmttypes.LightBlock, error)
}

// Check proves a payment with what a light client learns about the chain.
func (p Proof) Check(ctx context.Context, client LightClient, now time.Time) (types.Payment, error) {
	block, err := client.VerifyLightBlockAtHeight(ctx, p.HeaderHeight(), now)
	if err != nil {
		return types.Payment{}, err
	}
	return p.Verify(client.ChainID(), block.SignedHeader, block.ValidatorSet)
}
