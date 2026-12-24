// Package keeper carries the validators' vote extensions from one block into
// the next and hands each module its verified part.
package keeper

import (
	"cmp"
	"errors"
	"fmt"
	"slices"

	"cosmossdk.io/collections"
	corestore "cosmossdk.io/core/store"
	"github.com/cometbft/cometbft/crypto"
	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/codec"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/voteext/types"
)

// addressBytes is the length of a consensus address.
const addressBytes = crypto.AddressSize

// Keeper owns the slots and the tally of the last height.
type Keeper struct {
	validators baseapp.ValidatorStore
	slots      []types.Slot

	Schema collections.Schema
	Status collections.Item[types.Status]
	// Members has the addresses of the validator set in ascending order, and
	// Missing has, for each proposer, a bit for each of them whose vote its
	// latest block did not show. An export leaves both out, because the next
	// blocks tell them again. Until then every missing vote may be a hidden one.
	Members collections.Item[[]byte]
	Missing collections.Map[[]byte, []byte]
}

// NewKeeper takes the staking keeper as the source of consensus keys.
func NewKeeper(cdc codec.BinaryCodec, store corestore.KVStoreService, validators baseapp.ValidatorStore) *Keeper {
	sb := collections.NewSchemaBuilder(store)
	k := &Keeper{
		validators: validators,
		Status:     collections.NewItem(sb, types.StatusKey, "status", codec.CollValue[types.Status](cdc)),
		Members:    collections.NewItem(sb, types.MembersKey, "members", collections.BytesValue),
		Missing:    collections.NewMap(sb, types.MissingKey, "missing", collections.BytesKey, collections.BytesValue),
	}
	schema, err := sb.Build()
	if err != nil {
		panic(err)
	}
	k.Schema = schema
	return k
}

// RegisterSlot adds a module's slot. The set of slots is part of consensus,
// so it must not depend on a node's own configuration.
func (k *Keeper) RegisterSlot(s types.Slot) {
	info := s.Info()
	if info.Slot == 0 || info.MaxBytes == 0 || info.MaxBytes > types.MaxExtensionBytes || len(k.slots) == types.MaxSlots {
		panic(fmt.Sprintf("slot %d (%s) cannot be registered", info.Slot, info.Name))
	}
	if slices.ContainsFunc(k.slots, func(old types.Slot) bool { return old.Info().Slot == info.Slot }) {
		panic(fmt.Sprintf("slot %d (%s) is already registered", info.Slot, info.Name))
	}
	k.slots = append(k.slots, s)
	slices.SortFunc(k.slots, func(a, b types.Slot) int { return cmp.Compare(a.Info().Slot, b.Info().Slot) })
}

func (k *Keeper) status(ctx sdk.Context) (types.Status, error) {
	s, err := k.Status.Get(ctx)
	if errors.Is(err, collections.ErrNotFound) {
		return types.Status{}, nil
	}
	return s, err
}

// InitGenesis loads the status.
func (k *Keeper) InitGenesis(ctx sdk.Context, g types.GenesisState) error {
	if err := g.Validate(); err != nil {
		return err
	}
	return k.Status.Set(ctx, g.Status)
}

// ExportGenesis returns the status.
func (k *Keeper) ExportGenesis(ctx sdk.Context) (*types.GenesisState, error) {
	s, err := k.status(ctx)
	return &types.GenesisState{Status: s}, err
}
