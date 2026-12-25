package keeper

import (
	"context"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/attestation/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

type msgServer struct{ k *Keeper }

// NewMsgServerImpl returns the transaction service.
func NewMsgServerImpl(k *Keeper) types.MsgServer { return msgServer{k: k} }

var _ types.MsgServer = msgServer{}

func (s msgServer) RegisterIssuer(goCtx context.Context, msg *types.MsgRegisterIssuer) (*types.MsgRegisterIssuerResponse, error) {
	signer, err := pledgeway.Address("signer", msg.Signer)
	if err != nil {
		return nil, err
	}
	if err := s.k.RegisterIssuer(sdk.UnwrapSDKContext(goCtx), signer, msg.Issuer, msg.Key); err != nil {
		return nil, err
	}
	return &types.MsgRegisterIssuerResponse{}, nil
}

func (s msgServer) RotateKey(goCtx context.Context, msg *types.MsgRotateKey) (*types.MsgRotateKeyResponse, error) {
	signer, err := pledgeway.Address("signer", msg.Signer)
	if err != nil {
		return nil, err
	}
	if err := s.k.RotateKey(sdk.UnwrapSDKContext(goCtx), signer, msg.Issuer, msg.NewKey, msg.RetireKeyId); err != nil {
		return nil, err
	}
	return &types.MsgRotateKeyResponse{}, nil
}

func (s msgServer) ReportKey(goCtx context.Context, msg *types.MsgReportKey) (*types.MsgReportKeyResponse, error) {
	signer, err := pledgeway.Address("signer", msg.Signer)
	if err != nil {
		return nil, err
	}
	if err := s.k.ReportKey(sdk.UnwrapSDKContext(goCtx), signer, msg.Issuer, msg.KeyId, msg.CompromisedHeight); err != nil {
		return nil, err
	}
	return &types.MsgReportKeyResponse{}, nil
}

func (s msgServer) SubmitAttestation(goCtx context.Context, msg *types.MsgSubmitAttestation) (*types.MsgSubmitAttestationResponse, error) {
	submitter, err := pledgeway.Address("submitter", msg.Submitter)
	if err != nil {
		return nil, err
	}
	id, existing, err := s.k.SubmitAttestation(sdk.UnwrapSDKContext(goCtx), submitter, msg.Statement, msg.Signature)
	if err != nil {
		return nil, err
	}
	return &types.MsgSubmitAttestationResponse{Id: id, Existing: existing}, nil
}

func (s msgServer) Revoke(goCtx context.Context, msg *types.MsgRevoke) (*types.MsgRevokeResponse, error) {
	signer, err := pledgeway.Address("signer", msg.Signer)
	if err != nil {
		return nil, err
	}
	if err := s.k.Revoke(sdk.UnwrapSDKContext(goCtx), signer, msg.AttestationId, msg.Reason); err != nil {
		return nil, err
	}
	return &types.MsgRevokeResponse{}, nil
}

func (s msgServer) UpdateParams(goCtx context.Context, msg *types.MsgUpdateParams) (*types.MsgUpdateParamsResponse, error) {
	if msg.Authority != s.k.authority {
		return nil, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "only %s can set the parameters", s.k.authority)
	}
	if err := msg.Params.Validate(); err != nil {
		return nil, err
	}
	if err := s.k.Params.Set(goCtx, msg.Params); err != nil {
		return nil, err
	}
	return &types.MsgUpdateParamsResponse{}, nil
}
