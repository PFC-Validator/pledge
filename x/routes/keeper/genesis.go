package keeper

import (
	"context"
	"errors"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	transfertypes "github.com/cosmos/ibc-go/v11/modules/apps/transfer/types"

	"github.com/terra-money/core/v2/x/routes/types"
)

// InitGenesis restores the module's state. It refuses state that disagrees
// with itself, with the packets x/ibc holds or with the adapters this binary
// has. x/bank, x/ibc and the transfer module must have started first. Money
// missing from an account is not an error here: the next block's check opens
// an incident for it.
func (k *Keeper) InitGenesis(ctx sdk.Context, g types.GenesisState) error {
	if err := g.Validate(); err != nil {
		return err
	}
	if err := g.CheckCommitments(ctx.ChainID()); err != nil {
		return err
	}
	if err := k.checkAdapters(g); err != nil {
		return err
	}
	return atomic(ctx, func(ctx sdk.Context) error {
		if err := k.Params.Set(ctx, g.Params); err != nil {
			return err
		}
		if err := k.importRoutes(ctx, g); err != nil {
			return err
		}
		if err := k.importLedgers(ctx, g); err != nil {
			return err
		}
		if err := k.importRequests(ctx, g); err != nil {
			return err
		}
		return k.Operations.Import(ctx, g.Operations)
	})
}

// checkAdapters refuses state that would depend on an adapter that is not
// enabled here.
func (k *Keeper) checkAdapters(g types.GenesisState) error {
	if g.Params.SimulatedCctp != nil || len(g.SimulatedMints) > 0 {
		if _, err := k.adapter(types.SimulatedAdapter); err != nil {
			return err
		}
	}
	active := make(map[string]uint64, len(g.Routes))
	for _, r := range g.Routes {
		active[r.Id] = r.ActiveVersion
	}
	for _, v := range g.Versions {
		if v.Config.Cctp != nil && active[v.Route] == v.Version {
			if _, err := k.adapter(v.Config.Cctp.Adapter); err != nil {
				return err
			}
		}
	}
	return nil
}

func (k *Keeper) importRoutes(ctx sdk.Context, g types.GenesisState) error {
	for _, a := range g.Accounts {
		if err := k.Accounts.Set(ctx, a.Id, a); err != nil {
			return err
		}
	}
	for _, r := range g.Routes {
		if err := k.Routes.Set(ctx, r.Id, r); err != nil {
			return err
		}
	}
	for _, v := range g.Versions {
		if err := k.Versions.Set(ctx, collections.Join(v.Route, v.Version), v); err != nil {
			return err
		}
		if err := k.AccountRoutes.Set(ctx, collections.Join(v.Config.Account, v.Route)); err != nil {
			return err
		}
	}
	return nil
}

func (k *Keeper) importLedgers(ctx sdk.Context, g types.GenesisState) error {
	for _, l := range g.Ledgers {
		if err := k.setLedger(ctx, l); err != nil {
			return err
		}
	}
	for _, m := range g.Movements {
		if err := k.Movements.Set(ctx, collections.Join3(m.Account, m.Denom, m.Sequence), m); err != nil {
			return err
		}
	}
	for _, s := range g.Samples {
		if err := k.Samples.Set(ctx, collections.Join3(s.Account, s.Denom, uint64(s.Height)), s); err != nil {
			return err
		}
	}
	for _, i := range g.Incidents {
		if err := k.Incidents.Set(ctx, i.Id, i); err != nil {
			return err
		}
	}
	if g.Checked != nil {
		if err := k.Checked.Set(ctx, *g.Checked); err != nil {
			return err
		}
	}
	return k.NextIncident.Set(ctx, uint64(len(g.Incidents)))
}

func (k *Keeper) importRequests(ctx sdk.Context, g types.GenesisState) error {
	for _, r := range g.Requests {
		if err := k.Requests.Set(ctx, r.Terms.Request, r); err != nil {
			return err
		}
		if err := k.Commitments.Set(ctx, r.Commitment, r.Terms.Request); err != nil {
			return err
		}
		if err := k.RouteRequests.Set(ctx, collections.Join(r.Terms.Route, r.Terms.Request)); err != nil {
			return err
		}
		if r.State != types.RequestState_REQUEST_STATE_IN_FLIGHT {
			continue
		}
		for _, scope := range r.RiskScopes {
			if err := k.countRisk(ctx, scope, 1); err != nil {
				return err
			}
		}
	}
	for _, l := range g.Legs {
		if err := k.Legs.Set(ctx, collections.Join(l.Request, uint64(l.Index)), l); err != nil {
			return err
		}
		if l.Packet == nil {
			continue
		}
		// Without its commitment a packet could never be settled, and with one
		// it could be settled again.
		open := l.State == types.LegState_LEG_STATE_SUBMITTED
		if open != k.channels.HasPacketCommitment(ctx, transfertypes.PortID, l.Packet.Channel, l.Packet.Sequence) {
			return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "packet %d of %s is %s and x/ibc disagrees", l.Packet.Sequence, l.Packet.Channel, l.State)
		}
		if err := k.Packets.Set(ctx, collections.Join(l.Packet.Channel, l.Packet.Sequence), l.Request); err != nil {
			return err
		}
	}
	for _, r := range g.Receipts {
		if err := k.Receipts.Set(ctx, r.Request, r); err != nil {
			return err
		}
	}
	for _, e := range g.Evidence {
		if err := k.Evidence.Set(ctx, e.Id, e.Request); err != nil {
			return err
		}
	}
	for _, m := range g.SimulatedMints {
		if err := k.SimulatedMints.Set(ctx, m.Id, m); err != nil {
			return err
		}
		if confirmed, err := k.Evidence.Has(ctx, types.MintEvidence(m.Id)); err != nil {
			return err
		} else if confirmed {
			continue
		}
		if err := k.announce(ctx, m); err != nil {
			return err
		}
	}
	return nil
}

// ExportGenesis returns the module's whole state.
func (k *Keeper) ExportGenesis(ctx sdk.Context) (*types.GenesisState, error) {
	g := &types.GenesisState{}
	var err error
	collect := func(read func() error) {
		if err == nil {
			err = read()
		}
	}
	collect(func() (e error) { g.Params, e = k.Params.Get(ctx); return })
	collect(func() (e error) { g.Accounts, e = values(ctx, k.Accounts); return })
	collect(func() (e error) { g.Ledgers, e = values(ctx, k.Ledgers); return })
	collect(func() (e error) { g.Movements, e = values(ctx, k.Movements); return })
	collect(func() (e error) { g.Samples, e = values(ctx, k.Samples); return })
	collect(func() (e error) { g.Incidents, e = values(ctx, k.Incidents); return })
	collect(func() (e error) { g.Routes, e = values(ctx, k.Routes); return })
	collect(func() (e error) { g.Versions, e = values(ctx, k.Versions); return })
	collect(func() (e error) { g.Requests, e = values(ctx, k.Requests); return })
	collect(func() (e error) { g.Legs, e = values(ctx, k.Legs); return })
	collect(func() (e error) { g.Receipts, e = values(ctx, k.Receipts); return })
	collect(func() (e error) { g.SimulatedMints, e = values(ctx, k.SimulatedMints); return })
	collect(func() (e error) { g.Operations, e = k.Operations.Export(ctx); return })
	collect(func() error {
		return k.Evidence.Walk(ctx, nil, func(id, request string) (bool, error) {
			g.Evidence = append(g.Evidence, types.UsedEvidence{Id: id, Request: request})
			return false, nil
		})
	})
	collect(func() error {
		last, err := k.Checked.Get(ctx)
		if errors.Is(err, collections.ErrNotFound) {
			return nil
		}
		g.Checked = &last
		return err
	})
	return g, err
}

// values lists a table in key order.
func values[K, V any](ctx context.Context, table collections.Map[K, V]) ([]V, error) {
	it, err := table.Iterate(ctx, nil)
	if err != nil {
		return nil, err
	}
	return it.Values()
}

// Invariant checks every record against the others, and every packet against
// x/ibc. It does not compare balances: money that leaves an account outside
// the ledger is an incident and not a broken chain.
func (k *Keeper) Invariant(ctx sdk.Context) (string, bool) {
	if err := k.checkInvariant(ctx); err != nil {
		return sdk.FormatInvariant(types.ModuleName, "ledgers", err.Error()), true //nolint:staticcheck // the crisis keeper still uses it
	}
	return "", false
}

func (k *Keeper) checkInvariant(ctx sdk.Context) error {
	// x/crisis checks once in its own genesis, before this module's.
	if started, err := k.Params.Has(ctx); err != nil || !started {
		return err
	}
	g, err := k.ExportGenesis(ctx)
	if err != nil {
		return err
	}
	if err := g.Validate(); err != nil {
		return err
	}
	if err := g.CheckCommitments(ctx.ChainID()); err != nil {
		return err
	}
	for _, l := range g.Legs {
		if l.Packet == nil {
			continue
		}
		id, err := k.Packets.Get(ctx, collections.Join(l.Packet.Channel, l.Packet.Sequence))
		if err != nil || id != l.Request {
			return errorsmod.Wrapf(sdkerrors.ErrLogic, "the packet of request %s is not indexed", l.Request)
		}
		if open := l.State == types.LegState_LEG_STATE_SUBMITTED; open != k.channels.HasPacketCommitment(ctx, transfertypes.PortID, l.Packet.Channel, l.Packet.Sequence) {
			return errorsmod.Wrapf(sdkerrors.ErrLogic, "the packet of request %s is %s and x/ibc disagrees", l.Request, l.State)
		}
	}
	for _, r := range g.Requests {
		if id, err := k.Commitments.Get(ctx, r.Commitment); err != nil || id != r.Terms.Request {
			return errorsmod.Wrapf(sdkerrors.ErrLogic, "the commitment of request %s is not indexed", r.Terms.Request)
		}
	}
	return k.checkUnconfirmed(ctx, g)
}

// checkUnconfirmed adds the totals up again from the mints.
func (k *Keeper) checkUnconfirmed(ctx sdk.Context, g *types.GenesisState) error {
	want := make(map[[2]string]sdkmath.Int)
	for _, m := range g.SimulatedMints {
		confirmed, err := k.Evidence.Has(ctx, types.MintEvidence(m.Id))
		if err != nil {
			return err
		}
		if confirmed {
			continue
		}
		key := [2]string{m.Recipient, m.Denom}
		if sum, ok := want[key]; ok {
			want[key] = sum.Add(m.Amount)
		} else {
			want[key] = m.Amount
		}
	}
	entries := 0
	if err := k.Unconfirmed.Walk(ctx, nil, func(key pairKey, total sdkmath.Int) (bool, error) {
		entries++
		if sum, ok := want[[2]string{key.K1(), key.K2()}]; !ok || !sum.Equal(total) {
			return true, errorsmod.Wrapf(sdkerrors.ErrLogic, "the unconfirmed mints of %s to %s are not %s", key.K2(), key.K1(), total)
		}
		return false, nil
	}); err != nil {
		return err
	}
	if entries != len(want) {
		return errorsmod.Wrap(sdkerrors.ErrLogic, "an unconfirmed mint is not counted")
	}
	return nil
}
