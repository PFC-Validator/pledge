package keeper

import (
	"context"

	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/voteext/types"
)

type queryServer struct{ k *Keeper }

// NewQueryServerImpl returns the query service.
func NewQueryServerImpl(k *Keeper) types.QueryServer { return queryServer{k: k} }

func (q queryServer) Status(goCtx context.Context, _ *types.QueryStatusRequest) (*types.QueryStatusResponse, error) {
	status, err := q.k.status(sdk.UnwrapSDKContext(goCtx))
	if err != nil {
		return nil, err
	}
	res := &types.QueryStatusResponse{
		Status: status, EnvelopeVersion: types.EnvelopeVersion, MaxExtensionBytes: types.MaxExtensionBytes,
	}
	for _, s := range q.k.slots {
		res.Slots = append(res.Slots, s.Info())
	}
	return res, nil
}
