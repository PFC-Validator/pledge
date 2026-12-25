package keeper

import (
	"errors"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

func (k *Keeper) requireOwner(ctx sdk.Context, publisher, name string) error {
	addr, err := pledgeway.Address("publisher", publisher)
	if err != nil {
		return err
	}
	namespace := pledgeway.Namespace(name)
	owner, err := k.policy.NamespaceOwner(ctx, namespace)
	if err != nil {
		return err
	}
	if !owner.Equals(addr) {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%s does not own namespace %s", publisher, namespace)
	}
	return nil
}

// RegisterType publishes a type version and returns its schema hash. The
// same terms again change nothing. Other terms for the version are refused.
func (k *Keeper) RegisterType(ctx sdk.Context, msg *types.MsgRegisterType) ([]byte, error) {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	t := types.IntentType{
		Name: msg.Name, Version: msg.Version, Schema: msg.Schema, SchemaHash: pledgeway.Hash([]byte(msg.Schema)),
		Handler: msg.Handler, FillRule: msg.FillRule, Publisher: msg.Publisher, RegisteredHeight: ctx.BlockHeight(),
	}
	if err := t.Validate(params); err != nil {
		return nil, err
	}
	if err := k.requireOwner(ctx, t.Publisher, t.Name); err != nil {
		return nil, err
	}
	old, err := k.GetType(ctx, t.Name, t.Version)
	if err == nil {
		if old.Schema != t.Schema || old.Handler != t.Handler || old.FillRule != t.FillRule {
			return nil, errorsmod.Wrapf(pledgeway.ErrConflict, "intent type %s version %d", t.Name, t.Version)
		}
		return old.SchemaHash, nil
	}
	if !errors.Is(err, pledgeway.ErrNotFound) {
		return nil, err
	}
	if _, err := k.handler(t.Handler); err != nil {
		return nil, err
	}
	if err := k.Types.Set(ctx, keyOfType(t.Name, t.Version), t); err != nil {
		return nil, err
	}
	emit(ctx, types.EventTypeRegistered, t.Name, sdk.NewAttribute(types.AttributeTypeVersion, versionString(t.Version)))
	return t.SchemaHash, nil
}

// DeprecateType stops new intents of a version. Existing ones are unaffected.
func (k *Keeper) DeprecateType(ctx sdk.Context, publisher, name string, version uint32) error {
	t, err := k.GetType(ctx, name, version)
	if err != nil {
		return err
	}
	if err := k.requireOwner(ctx, publisher, name); err != nil {
		return err
	}
	if t.Deprecated {
		return nil
	}
	t.Deprecated = true
	if err := k.Types.Set(ctx, keyOfType(name, version), t); err != nil {
		return err
	}
	emit(ctx, types.EventTypeDeprecated, name, sdk.NewAttribute(types.AttributeTypeVersion, versionString(version)))
	return nil
}
