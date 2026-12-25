package keeper

import (
	"context"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/routes/types"
)

type msgServer struct{ k *Keeper }

var _ types.MsgServer = msgServer{}

// NewMsgServerImpl returns the module's message service. No message reports
// how a packet ended: only x/ibc can, with a proof.
func NewMsgServerImpl(k *Keeper) types.MsgServer { return msgServer{k: k} }

func (s msgServer) CreateAccount(ctx context.Context, msg *types.MsgCreateAccount) (*types.MsgCreateAccountResponse, error) {
	a, err := s.k.CreateAccount(sdk.UnwrapSDKContext(ctx), msg)
	if err != nil {
		return nil, err
	}
	return &types.MsgCreateAccountResponse{Address: a.Address}, nil
}

func (s msgServer) SetRoute(ctx context.Context, msg *types.MsgSetRoute) (*types.MsgSetRouteResponse, error) {
	if err := s.k.SetRoute(sdk.UnwrapSDKContext(ctx), msg); err != nil {
		return nil, err
	}
	return &types.MsgSetRouteResponse{}, nil
}

func (s msgServer) ActivateRoute(ctx context.Context, msg *types.MsgActivateRoute) (*types.MsgActivateRouteResponse, error) {
	if err := s.k.ActivateRoute(sdk.UnwrapSDKContext(ctx), msg); err != nil {
		return nil, err
	}
	return &types.MsgActivateRouteResponse{}, nil
}

func (s msgServer) OpenRequest(ctx context.Context, msg *types.MsgOpenRequest) (*types.MsgOpenRequestResponse, error) {
	commitment, err := s.k.OpenRequest(sdk.UnwrapSDKContext(ctx), msg)
	if err != nil {
		return nil, err
	}
	return &types.MsgOpenRequestResponse{Commitment: commitment}, nil
}

func (s msgServer) ReportBurn(ctx context.Context, msg *types.MsgReportBurn) (*types.MsgReportBurnResponse, error) {
	if err := s.k.ReportBurn(sdk.UnwrapSDKContext(ctx), msg); err != nil {
		return nil, err
	}
	return &types.MsgReportBurnResponse{}, nil
}

func (s msgServer) ConfirmAttestation(ctx context.Context, msg *types.MsgConfirmAttestation) (*types.MsgConfirmAttestationResponse, error) {
	if err := s.k.ConfirmAttestation(sdk.UnwrapSDKContext(ctx), msg); err != nil {
		return nil, err
	}
	return &types.MsgConfirmAttestationResponse{}, nil
}

func (s msgServer) ConfirmMint(ctx context.Context, msg *types.MsgConfirmMint) (*types.MsgConfirmMintResponse, error) {
	if err := s.k.ConfirmMint(sdk.UnwrapSDKContext(ctx), msg); err != nil {
		return nil, err
	}
	return &types.MsgConfirmMintResponse{}, nil
}

func (s msgServer) SimulateMint(ctx context.Context, msg *types.MsgSimulateMint) (*types.MsgSimulateMintResponse, error) {
	mint, err := s.k.SimulateMint(sdk.UnwrapSDKContext(ctx), msg)
	if err != nil {
		return nil, err
	}
	return &types.MsgSimulateMintResponse{Mint: mint.Id}, nil
}

func (s msgServer) Dispatch(ctx context.Context, msg *types.MsgDispatch) (*types.MsgDispatchResponse, error) {
	packet, err := s.k.Dispatch(sdk.UnwrapSDKContext(ctx), msg.Request, msg.Signer, msg.Signer)
	if err != nil {
		return nil, err
	}
	return &types.MsgDispatchResponse{Packet: packet}, nil
}

func (s msgServer) Recover(ctx context.Context, msg *types.MsgRecover) (*types.MsgRecoverResponse, error) {
	recovered, err := s.k.Recover(sdk.UnwrapSDKContext(ctx), msg)
	if err != nil {
		return nil, err
	}
	return &types.MsgRecoverResponse{Recovered: recovered}, nil
}

func (s msgServer) ObserveBalance(ctx context.Context, msg *types.MsgObserveBalance) (*types.MsgObserveBalanceResponse, error) {
	sample, incident, err := s.k.ObserveBalance(sdk.UnwrapSDKContext(ctx), msg)
	if err != nil {
		return nil, err
	}
	return &types.MsgObserveBalanceResponse{Sample: sample, Incident: incident}, nil
}

func (s msgServer) Correct(ctx context.Context, msg *types.MsgCorrect) (*types.MsgCorrectResponse, error) {
	return s.k.Correct(sdk.UnwrapSDKContext(ctx), msg)
}

func (s msgServer) BookMint(ctx context.Context, msg *types.MsgBookMint) (*types.MsgBookMintResponse, error) {
	return s.k.BookMint(sdk.UnwrapSDKContext(ctx), msg)
}

func (s msgServer) Resume(ctx context.Context, msg *types.MsgResume) (*types.MsgResumeResponse, error) {
	if err := s.k.Resume(sdk.UnwrapSDKContext(ctx), msg); err != nil {
		return nil, err
	}
	return &types.MsgResumeResponse{}, nil
}

func (s msgServer) UpdateParams(ctx context.Context, msg *types.MsgUpdateParams) (*types.MsgUpdateParamsResponse, error) {
	if msg.Authority != s.k.authority {
		return nil, errorsmod.Wrapf(govtypes.ErrInvalidSigner, "%s is not the authority", msg.Authority)
	}
	if err := msg.Params.Validate(); err != nil {
		return nil, err
	}
	if msg.Params.SimulatedCctp != nil {
		if _, err := s.k.adapter(types.SimulatedAdapter); err != nil {
			return nil, errorsmod.Wrap(pledgeway.ErrNotAllowed, "this network has no simulated CCTP")
		}
	}
	if err := s.k.Params.Set(sdk.UnwrapSDKContext(ctx), msg.Params); err != nil {
		return nil, err
	}
	return &types.MsgUpdateParamsResponse{}, nil
}
