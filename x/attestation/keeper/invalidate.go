package keeper

import (
	"errors"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/attestation/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// Revoke withdraws a record from the current height on. The same revocation
// again changes nothing.
func (k *Keeper) Revoke(ctx sdk.Context, signer sdk.AccAddress, id, reason string) error {
	if err := types.ValidateReason(reason); err != nil {
		return err
	}
	a, err := k.GetAttestation(ctx, id)
	if err != nil {
		return err
	}
	if _, err := k.governed(ctx, signer, a.Statement.Issuer); err != nil {
		return err
	}
	// Succeeding here would leave the signer thinking that the fact is
	// withdrawn while its correction still stands.
	if a.CorrectedBy != "" {
		return errorsmod.Wrapf(pledgeway.ErrState, "attestation %s was corrected by %s, revoke that one", id, a.CorrectedBy)
	}
	if a.RevokedHeight != 0 {
		if a.RevokeReason != reason {
			return errorsmod.Wrapf(pledgeway.ErrConflict, "attestation %s was revoked for another reason", id)
		}
		return nil
	}
	return k.invalidate(ctx, a, types.ReasonRevoked, reason, func(a *types.Attestation) {
		a.RevokedHeight, a.RevokeReason = ctx.BlockHeight(), reason
	})
}

// invalidate stores the change that ends a record's reliability and tells the
// consumers, unless they already heard that this record is unreliable.
func (k *Keeper) invalidate(ctx sdk.Context, a types.Attestation, reason, detail string, change func(*types.Attestation)) error {
	told, err := k.told(ctx, a)
	if err != nil {
		return err
	}
	change(&a)
	if err := k.Attestations.Set(ctx, a.Id, a); err != nil {
		return err
	}
	emitRevoked(ctx, a, reason, detail)
	if !told {
		k.notify(ctx, a, reason)
	}
	return nil
}

func emitRevoked(ctx sdk.Context, a types.Attestation, reason, detail string) {
	ctx.EventManager().EmitEvent(event(types.EventEvidenceRevoked, a.Id,
		sdk.NewAttribute(types.AttributeIssuer, a.Statement.Issuer),
		sdk.NewAttribute(types.AttributeSubject, a.Statement.Subject),
		sdk.NewAttribute(types.AttributeReason, reason),
		sdk.NewAttribute(types.AttributeDetail, detail)))
}

// told reports whether the hooks already ran for the record. They run once,
// for the first of a revocation, a correction and a key report. Expiry does
// not count, because hooks are not run for it and a consumer that acted on
// the record beforehand still needs to hear.
func (k *Keeper) told(ctx sdk.Context, a types.Attestation) (bool, error) {
	if a.RevokedHeight != 0 || a.CorrectedBy != "" {
		return true, nil
	}
	key, err := k.GetKey(ctx, a.Statement.Issuer, a.Statement.KeyId)
	if err != nil {
		return false, err
	}
	from, err := k.toldFrom(ctx, key)
	if err != nil || from == nil {
		return false, err
	}
	return a.AcceptedHeight > from.K1() || a.AcceptedHeight == from.K1() && a.Id >= from.K2(), nil
}

// toldFrom returns the position from which on the key's records have been
// swept, or nil when none have.
func (k *Keeper) toldFrom(ctx sdk.Context, key types.IssuerKey) (*position, error) {
	if key.CompromisedHeight == 0 {
		return nil, nil
	}
	from := collections.Join(key.CompromisedHeight, "")
	s, err := k.KeySweeps.Get(ctx, collections.Join(key.Issuer, key.KeyId))
	switch {
	case err == nil:
		from = collections.Join(s.ToldHeight, s.ToldId)
	case !errors.Is(err, collections.ErrNotFound):
		return nil, err
	}
	return &from, nil
}

// notify runs the hooks. A consumer must not be able to stop a revocation, so
// a hook that fails loses its own writes and nothing else, and an event says
// so. The record stays invalid either way, and consumers check it with Verify
// before they rely on it.
func (k *Keeper) notify(ctx sdk.Context, a types.Attestation, reason string) {
	if k.hooks == nil {
		return
	}
	meter := storetypes.NewGasMeter(types.HookGasLimit)
	err := k.runHooks(ctx.WithGasMeter(meter), a, reason)
	// Running out here is the sender's own limit and fails the transaction.
	ctx.GasMeter().ConsumeGas(meter.GasConsumedToLimit(), "attestation hooks")
	if err != nil {
		ctx.Logger().Error("attestation hook failed", "attestation", a.Id, "reason", reason, "error", err)
		ctx.EventManager().EmitEvent(event(types.EventHookFailed, a.Id,
			sdk.NewAttribute(types.AttributeSubject, a.Statement.Subject),
			sdk.NewAttribute(types.AttributeReason, reason),
			sdk.NewAttribute(types.AttributeError, err.Error())))
	}
}

func (k *Keeper) runHooks(ctx sdk.Context, a types.Attestation, reason string) (err error) {
	defer func() {
		switch r := recover().(type) {
		case nil:
		case storetypes.ErrorOutOfGas, storetypes.ErrorGasOverflow:
			err = errorsmod.Wrapf(pledgeway.ErrLimit, "the hook used more than %d gas", types.HookGasLimit)
		default:
			ctx.Logger().Error("attestation hook panicked", "panic", r)
			err = errorsmod.Wrap(pledgeway.ErrState, "the hook panicked")
		}
	}()
	cached, write := ctx.CacheContext()
	if err := k.hooks.AttestationInvalidated(cached, a, reason); err != nil {
		return err
	}
	write()
	return nil
}

// sweep tells consumers about the records that a reported key signed, from
// the newest down to the compromised height, and stops at either limit. told
// is where an earlier sweep got to. Verify treats every one of these records
// as invalid from the report on, however far the sweep is. It returns how
// many records it visited.
func (k *Keeper) sweep(ctx sdk.Context, key types.IssuerKey, told *position, records int, gas uint64) (int, error) {
	ref := collections.Join(key.Issuer, key.KeyId)
	page, more, err := k.unswept(ctx, key, told, records)
	if err != nil {
		return 0, err
	}
	start := ctx.GasMeter().GasConsumed()
	for n, at := range page {
		if n > 0 && ctx.GasMeter().GasConsumed()-start >= gas {
			page, more = page[:n], true
			break
		}
		a, err := k.GetAttestation(ctx, at.K2())
		if err != nil {
			return 0, err
		}
		if a.RevokedHeight == 0 && a.CorrectedBy == "" {
			emitRevoked(ctx, a, types.ReasonKeyCompromised, key.KeyId)
			k.notify(ctx, a, types.ReasonKeyCompromised)
		}
	}
	if !more {
		return len(page), k.KeySweeps.Remove(ctx, ref)
	}
	last := page[len(page)-1]
	return len(page), k.KeySweeps.Set(ctx, ref, types.KeySweep{
		Issuer: key.Issuer, KeyId: key.KeyId, ToldHeight: last.K1(), ToldId: last.K2(),
	})
}

// unswept lists the next records to visit and whether there are more. The
// list is complete before any hook runs, so that no hook writes to a store
// under an open iterator.
func (k *Keeper) unswept(ctx sdk.Context, key types.IssuerKey, told *position, limit int) (page []position, more bool, err error) {
	rng := collections.NewPrefixedPairRange[keyRef, position](collections.Join(key.Issuer, key.KeyId)).
		StartInclusive(collections.Join(key.CompromisedHeight, "")).Descending()
	if told != nil {
		rng = rng.EndExclusive(*told)
	}
	err = k.Signed.Walk(ctx, rng, func(entry collections.Pair[keyRef, position]) (bool, error) {
		if more = len(page) == limit; !more {
			page = append(page, entry.K2())
		}
		return more, nil
	})
	return page, more, err
}

// EndBlocker carries on with unfinished sweeps, within the block limits, and
// records the expiry times that passed.
func (k *Keeper) EndBlocker(ctx sdk.Context) error {
	if err := k.markExpiries(ctx); err != nil {
		return err
	}
	var pending []keyRef
	if err := k.KeySweeps.Walk(ctx, nil, func(ref keyRef, _ types.KeySweep) (bool, error) {
		pending = append(pending, ref)
		return len(pending) == types.SweepBlockRecords, nil
	}); err != nil {
		return err
	}
	records, start := types.SweepBlockRecords, ctx.GasMeter().GasConsumed()
	for _, ref := range pending {
		used := ctx.GasMeter().GasConsumed() - start
		if records == 0 || used >= types.SweepBlockGas {
			break
		}
		key, err := k.GetKey(ctx, ref.K1(), ref.K2())
		if err != nil {
			return err
		}
		told, err := k.toldFrom(ctx, key)
		if err != nil {
			return err
		}
		visited, err := k.sweep(ctx, key, told, records, types.SweepBlockGas-used)
		if err != nil {
			return err
		}
		records -= visited
	}
	return nil
}
