package receipt_test

import (
	"context"
	"testing"
	"time"

	cmtdb "github.com/cometbft/cometbft-db"
	abci "github.com/cometbft/cometbft/abci/types"
	cmtbytes "github.com/cometbft/cometbft/libs/bytes"
	"github.com/cometbft/cometbft/light"
	"github.com/cometbft/cometbft/light/provider"
	"github.com/cometbft/cometbft/light/provider/mock"
	lightdb "github.com/cometbft/cometbft/light/store/db"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	rpcclient "github.com/cometbft/cometbft/rpc/client"
	coretypes "github.com/cometbft/cometbft/rpc/core/types"
	cmttypes "github.com/cometbft/cometbft/types"
	cmtversion "github.com/cometbft/cometbft/version"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/stretchr/testify/require"

	"cosmossdk.io/log/v2"
	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/store/v2/rootmulti"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/payments/receipt"
	"github.com/terra-money/core/v2/x/payments/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

const chainID = "Pledgeway-1"

// node answers store queries as a full node does.
type node struct{ store *rootmulti.Store }

func (n node) ABCIQueryWithOptions(_ context.Context, path string, data cmtbytes.HexBytes, o rpcclient.ABCIQueryOptions) (*coretypes.ResultABCIQuery, error) {
	res, err := n.store.Query(&storetypes.RequestQuery{Path: path[len("/store"):], Data: data, Height: o.Height, Prove: o.Prove})
	if err != nil {
		return nil, err
	}
	return &coretypes.ResultABCIQuery{Response: abci.ResponseQuery(*res)}, nil
}

func TestProof(t *testing.T) {
	keys := storetypes.NewKVStoreKeys(types.StoreKey, "bank")
	store := rootmulti.NewStore(dbm.NewMemDB(), log.NewNopLogger())
	for _, k := range keys {
		store.MountStoreWithDB(k, storetypes.StoreTypeIAVL, nil)
	}
	require.NoError(t, store.LoadLatestVersion())
	payee := sdk.AccAddress(make([]byte, 20)).String()
	payment := types.Payment{Payer: payee, Authorization: pledgeway.HashHex(nil), Charge: types.Charge{
		ChainId: chainID, Payee: payee, Id: "c1", Scheme: types.SchemeExact, Denom: "utestusd", Amount: sdkmath.NewInt(10), ResourceHash: pledgeway.Hash(nil),
	}}
	key, err := types.PaymentStoreKey(payee, "c1")
	require.NoError(t, err)
	value, err := payment.Marshal()
	require.NoError(t, err)
	store.GetKVStore(keys[types.StoreKey]).Set(key, value)
	store.GetKVStore(keys["bank"]).Set([]byte("x"), []byte("y"))
	commit := store.Commit()

	validators, signers := cmttypes.RandValidatorSet(4, 10)
	header := sign(t, commit.Version+1, commit.Hash, validators, signers)

	proof, err := receipt.Fetch(context.Background(), node{store}, payee, "c1", commit.Version)
	require.NoError(t, err)
	got, err := proof.Verify(chainID, header, validators)
	require.NoError(t, err)
	require.Equal(t, payment, got)

	// Someone who trusts one earlier block learns the rest from any node.
	first := sign(t, commit.Version, pledgeway.Hash([]byte("state before")), validators, signers)
	source := mock.New(chainID, map[int64]*cmttypes.SignedHeader{first.Height: first, header.Height: header},
		map[int64]*cmttypes.ValidatorSet{first.Height: validators, header.Height: validators})
	client, err := light.NewClient(context.Background(), chainID, light.TrustOptions{Period: time.Hour, Height: first.Height, Hash: first.Hash()},
		source, []provider.Provider{source}, lightdb.New(cmtdb.NewMemDB(), chainID))
	require.NoError(t, err)
	got, err = proof.Check(context.Background(), client, time.Unix(1_010, 0))
	require.NoError(t, err)
	require.Equal(t, payment, got)
	later := proof
	later.Height++
	_, err = later.Check(context.Background(), client, time.Unix(1_010, 0))
	require.Error(t, err)

	_, err = receipt.Fetch(context.Background(), node{store}, payee, "c2", commit.Version)
	require.ErrorIs(t, err, receipt.ErrNotPaid)

	// Whatever a lying node or service changes, the proof fails.
	larger := payment
	larger.Charge.Amount = sdkmath.NewInt(20)
	forged := proof
	forged.Payment, err = larger.Marshal()
	require.NoError(t, err)
	_, err = forged.Verify(chainID, header, validators)
	require.ErrorContains(t, err, "does not lead")
	forged = proof
	forged.Ops = nil
	_, err = forged.Verify(chainID, header, validators)
	require.Error(t, err)

	others, theirs := cmttypes.RandValidatorSet(4, 10)
	_, err = proof.Verify(chainID, sign(t, commit.Version+1, commit.Hash, others, theirs), validators)
	require.Error(t, err)
	_, err = proof.Verify(chainID, sign(t, commit.Version+1, pledgeway.Hash([]byte("other state")), validators, signers), validators)
	require.ErrorContains(t, err, "does not lead")
	_, err = proof.Verify(chainID, sign(t, commit.Version+2, commit.Hash, validators, signers), validators)
	require.ErrorContains(t, err, "does not follow")
	_, err = proof.Verify("other-1", header, validators)
	require.Error(t, err)
	_, err = proof.Verify(chainID, nil, validators)
	require.Error(t, err)
}

// sign makes the header of a block that every validator committed.
func sign(t *testing.T, height int64, appHash []byte, validators *cmttypes.ValidatorSet, signers []cmttypes.PrivValidator) *cmttypes.SignedHeader {
	t.Helper()
	now := time.Unix(1_000+height, 0).UTC()
	id := cmttypes.BlockID{Hash: pledgeway.Hash([]byte("previous")), PartSetHeader: cmttypes.PartSetHeader{Total: 1, Hash: pledgeway.Hash(nil)}}
	h := &cmttypes.Header{
		ChainID: chainID, Height: height, Time: now, LastBlockID: id, AppHash: appHash, ValidatorsHash: validators.Hash(),
		NextValidatorsHash: validators.Hash(), ProposerAddress: validators.Validators[0].Address,
		LastCommitHash: pledgeway.Hash(nil), DataHash: pledgeway.Hash(nil), ConsensusHash: pledgeway.Hash(nil),
		LastResultsHash: pledgeway.Hash(nil), EvidenceHash: pledgeway.Hash(nil),
	}
	h.Version.Block = cmtversion.BlockProtocol
	block := cmttypes.BlockID{Hash: h.Hash(), PartSetHeader: id.PartSetHeader}
	votes := cmttypes.NewVoteSet(chainID, height, 0, cmtproto.PrecommitType, validators)
	commit, err := cmttypes.MakeExtCommit(block, height, 0, votes, signers, now, false)
	require.NoError(t, err)
	return &cmttypes.SignedHeader{Header: h, Commit: commit.ToCommit()}
}
