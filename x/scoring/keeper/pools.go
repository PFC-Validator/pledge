package keeper

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math/big"
	"slices"

	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	lptypes "github.com/terra-money/core/v2/x/alliancelp/types"
	liquidity "github.com/terra-money/core/v2/x/liquidity/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	oracletypes "github.com/terra-money/core/v2/x/priceoracle/types"
	"github.com/terra-money/core/v2/x/scoring/types"
)

// Reading is what a pool holds.
type Reading struct {
	// Reserves are in ascending order of denom.
	Reserves [2]sdk.Coin
	Shares   sdkmath.Int
	// Managed is how many of the shares the Alliance LP book has.
	Managed   sdkmath.Int
	LPDenom   string
	Simulated bool
}

// PoolReader reads a pool.
type PoolReader interface {
	ReadPool(ctx sdk.Context, pool types.Pool) (Reading, error)
}

// Book is the part of x/alliancelp that knows venues.
type Book interface {
	GetPool(ctx sdk.Context, venue string) (lptypes.Pool, error)
	ManagedShares(ctx sdk.Context, venue string) (sdkmath.Int, error)
}

// Contracts is the part of x/wasm that asks a contract.
type Contracts interface {
	QuerySmart(ctx context.Context, contract sdk.AccAddress, query []byte) ([]byte, error)
}

// Pools reads the venues of the LP book and pair contracts.
type Pools struct {
	Book      Book
	Contracts Contracts
}

// ReadPool implements PoolReader.
func (p Pools) ReadPool(ctx sdk.Context, pool types.Pool) (Reading, error) {
	if pool.Contract != "" {
		return p.contract(ctx, pool.Contract)
	}
	v, err := p.Book.GetPool(ctx, pool.Id)
	if err != nil {
		return Reading{}, err
	}
	managed, err := p.Book.ManagedShares(ctx, pool.Id)
	if err == nil && !v.Open {
		err = errorsmod.Wrapf(pledgeway.ErrHeld, "pool %s takes no liquidity", pool.Id)
	}
	return Reading{Reserves: v.Reserves, Shares: v.Shares, Managed: managed, LPDenom: v.ShareDenom, Simulated: v.Simulated}, err
}

// assetInfo names an asset the way pair contracts do.
type assetInfo struct {
	Native *struct {
		Denom string `json:"denom"`
	} `json:"native_token"`
}

// amount is a number in a contract's answer. Its length is checked before it
// is parsed: a contract can write millions of digits for little gas, and
// parsing them takes seconds that nothing pays for.
type amount struct{ sdkmath.Int }

func (a *amount) UnmarshalJSON(raw []byte) error {
	const digits = 39 // of 2^128
	if len(raw) < 3 || len(raw) > digits+2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return errNotAnAmount
	}
	for _, c := range raw[1 : len(raw)-1] {
		if c < '0' || c > '9' {
			return errNotAnAmount
		}
	}
	v, ok := sdkmath.NewIntFromString(string(raw[1 : len(raw)-1]))
	if !ok {
		return errNotAnAmount
	}
	a.Int = v
	return nil
}

var errNotAnAmount = errors.New("not an amount")

// contract asks a pair contract that speaks the Terraswap language, as the
// pairs of Astroport do. Both assets have to be coins of the bank.
func (p Pools) contract(ctx sdk.Context, address string) (Reading, error) {
	r := Reading{Managed: sdkmath.ZeroInt()}
	contract, err := pledgeway.Address("contract", address)
	if err != nil {
		return r, err
	}
	var pair struct {
		LiquidityToken json.RawMessage `json:"liquidity_token"`
	}
	if err := p.ask(ctx, contract, `{"pair":{}}`, &pair); err != nil {
		return r, err
	}
	// It is a name, or an asset like the others.
	var info assetInfo
	if json.Unmarshal(pair.LiquidityToken, &r.LPDenom) != nil && json.Unmarshal(pair.LiquidityToken, &info) == nil && info.Native != nil {
		r.LPDenom = info.Native.Denom
	}
	var pool struct {
		Assets []struct {
			Info   assetInfo `json:"info"`
			Amount amount    `json:"amount"`
		} `json:"assets"`
		TotalShare amount `json:"total_share"`
	}
	if err := p.ask(ctx, contract, `{"pool":{}}`, &pool); err != nil {
		return r, err
	}
	if len(pool.Assets) != 2 {
		return r, errorsmod.Wrapf(pledgeway.ErrNotAllowed, "pair %s does not have two assets", address)
	}
	for i, a := range pool.Assets {
		if a.Info.Native == nil {
			return r, errorsmod.Wrapf(pledgeway.ErrNotAllowed, "an asset of pair %s is not a coin of the bank", address)
		}
		r.Reserves[i] = sdk.Coin{Denom: a.Info.Native.Denom, Amount: a.Amount.Int}
	}
	if r.Reserves[0].Denom > r.Reserves[1].Denom {
		r.Reserves[0], r.Reserves[1] = r.Reserves[1], r.Reserves[0]
	}
	r.Shares = pool.TotalShare.Int
	return r, nil
}

// maxAnswer is the longest answer of a contract that is looked at.
const maxAnswer = 16 << 10

// ask puts a question to a contract. The errors leave out what the contract
// said, because that can be of any length.
func (p Pools) ask(ctx sdk.Context, contract sdk.AccAddress, query string, answer any) error {
	raw, err := p.Contracts.QuerySmart(ctx, contract, []byte(query))
	if err != nil {
		return errorsmod.Wrapf(pledgeway.ErrState, "pair %s refused %s", contract, query)
	}
	if len(raw) > maxAnswer || json.Unmarshal(raw, answer) != nil {
		return errorsmod.Wrapf(pledgeway.ErrState, "pair %s gave no valid answer to %s", contract, query)
	}
	return nil
}

// maxAmount bounds what a pool can claim to hold, and with it the arithmetic.
var maxAmount = sdkmath.NewIntFromBigInt(new(big.Int).Lsh(big.NewInt(1), 128))

// maxDecimals bounds the arithmetic whatever a feed says.
const maxDecimals = 36

// read returns a pool's reading when it is one that can be scored.
func (k *Keeper) read(ctx sdk.Context, set types.PoolSet, pool types.Pool) (Reading, [2]liquidity.Asset, error) {
	var assets [2]liquidity.Asset
	r, err := k.Pools.ReadPool(ctx, pool)
	if err != nil {
		return r, assets, err
	}
	for i, c := range r.Reserves {
		j := slices.IndexFunc(set.Assets, func(a liquidity.Asset) bool { return a.Denom == c.Denom })
		if j < 0 || i > 0 && r.Reserves[0].Denom == c.Denom {
			return r, assets, errorsmod.Wrapf(pledgeway.ErrNotAllowed, "pool %s holds %.80q, which has no price here", pool.Id, c.Denom)
		}
		assets[i] = set.Assets[j]
	}
	if r.LPDenom != pool.LpDenom {
		return r, assets, errorsmod.Wrapf(pledgeway.ErrState, "the LP denom of pool %s is %.80q", pool.Id, r.LPDenom)
	}
	for _, v := range []sdkmath.Int{r.Reserves[0].Amount, r.Reserves[1].Amount, r.Shares, r.Managed} {
		if v.IsNil() || v.IsNegative() || v.GT(maxAmount) {
			return r, assets, errorsmod.Wrapf(pledgeway.ErrState, "pool %s holds an impossible amount", pool.Id)
		}
	}
	return r, assets, nil
}

// value is what an amount is worth at the oracle's price.
func (k *Keeper) value(ctx sdk.Context, set types.PoolSet, a liquidity.Asset, amount sdkmath.Int, simulated bool) (sdkmath.Int, error) {
	if a.Feed == "" {
		return liquidity.NewMark(a, sdkmath.OneInt(), 0, set.UnitExponent).Value(amount), nil
	}
	p, s, err := k.Prices.Price(ctx, a.Feed)
	switch {
	case err != nil:
		return sdkmath.Int{}, err
	case s != oracletypes.PriceState_PRICE_STATE_FRESH:
		return sdkmath.Int{}, errorsmod.Wrapf(pledgeway.ErrHeld, "the price of %s is %s", a.Denom, s)
	case p.Base != a.Base || p.Quote != set.Unit || p.Decimals > maxDecimals || p.Value.IsNil() || !p.Value.IsPositive() || p.Value.GT(maxAmount):
		return sdkmath.Int{}, errorsmod.Wrapf(pledgeway.ErrHeld, "feed %s is not the price of %s in %s", a.Feed, a.Base, set.Unit)
	case !simulated && (p.Simulated || p.Shadow):
		return sdkmath.Int{}, errorsmod.Wrapf(pledgeway.ErrHeld, "feed %s is not for real money", a.Feed)
	}
	return liquidity.NewMark(a, p.Value, p.Decimals, set.UnitExponent).Value(amount), nil
}

// due decides whether a pool is read in this block, by the hash of the state
// after the last one. Users cannot tell in advance. The maker of the last block
// could try several until this one is read, which is why a sample is the worse
// of two readings that follow blocks of different makers.
func due(ctx sdk.Context, pool string, every uint64) bool {
	h := sha256.New()
	h.Write(ctx.BlockHeader().AppHash)
	h.Write(binary.BigEndian.AppendUint64(nil, uint64(ctx.BlockHeight())))
	h.Write([]byte(pool))
	return binary.BigEndian.Uint64(h.Sum(nil))%every == 0
}

// sample reads the pools whose turn it is. A pool that cannot be read is
// counted as that and stops nothing else.
func (k *Keeper) sample(ctx sdk.Context) {
	set, err := k.PoolSet.Get(ctx)
	if err != nil || len(set.Pools) == 0 {
		return
	}
	params, err := k.Params.Get(ctx)
	if err != nil {
		return
	}
	state, err := k.State.Get(ctx)
	if err != nil {
		return
	}
	for _, pool := range set.Pools {
		if !due(ctx, pool.Id, params.SampleBlocks) {
			continue
		}
		k.contained(ctx, "sample "+pool.Id, func(ctx sdk.Context) error {
			r, err := k.PoolRecords.Get(ctx, pool.Id)
			if err != nil {
				return err
			}
			// If nobody else makes a block for so long, there is only one maker.
			if r.OpenHeight > 0 && len(state.Maker) > 0 && bytes.Equal(r.OpenMaker, state.Maker) &&
				ctx.BlockHeight()-r.OpenHeight < soleMaker*int64(params.SampleBlocks) {
				return nil
			}
			var m measured
			failed := limited(ctx, params.SampleGas, func(ctx sdk.Context) (err error) {
				m, err = k.measure(ctx, set, pool)
				return err
			})
			if r.OpenHeight > 0 {
				closeSample(&r, m, failed != nil)
			} else {
				r.OpenHeight, r.OpenFailed, r.OpenDepth, r.OpenMaker = ctx.BlockHeight(), failed != nil, sdkmath.ZeroInt(), state.Maker
				if failed == nil {
					r.OpenDepth, r.OpenGapBps = m.depth, m.gapBps
				}
			}
			return k.PoolRecords.Set(ctx, pool.Id, r)
		})
	}
}

// soleMaker is after how many times sample_blocks a sample is closed whoever
// made the last block. With a second maker it is all but certain that a reading
// came before that.
const soleMaker = 20

// remember keeps who made this block for the readings of the next.
func (k *Keeper) remember(ctx sdk.Context) error {
	state, err := k.State.Get(ctx)
	if err != nil || bytes.Equal(state.Maker, ctx.BlockHeader().ProposerAddress) {
		return err
	}
	state.Maker = ctx.BlockHeader().ProposerAddress
	return k.State.Set(ctx, state)
}

// measured is one reading.
type measured struct {
	depth, share sdkmath.Int
	gapBps       uint64
}

// closeSample counts the worse of a sample's two readings.
func closeSample(r *types.PoolRecord, m measured, failed bool) {
	r.Samples++
	if !failed && !r.OpenFailed {
		r.Readable++
		r.Depth = r.Depth.Add(sdkmath.MinInt(r.OpenDepth, m.depth))
		r.GapBps += max(r.OpenGapBps, m.gapBps)
		if m.share.IsPositive() {
			r.ShareValue = m.share
			if r.FirstShareValue.IsZero() {
				r.FirstShareValue = m.share
			}
		}
	}
	r.OpenHeight, r.OpenFailed, r.OpenDepth, r.OpenGapBps, r.OpenMaker = 0, false, sdkmath.ZeroInt(), 0, nil
}

// measure takes one reading. An empty pool has no depth, which is not the same
// as one that cannot be read.
func (k *Keeper) measure(ctx sdk.Context, set types.PoolSet, pool types.Pool) (measured, error) {
	r, assets, err := k.read(ctx, set, pool)
	if err != nil {
		return measured{}, err
	}
	var values [2]sdkmath.Int
	for i, a := range assets {
		if values[i], err = k.value(ctx, set, a, r.Reserves[i].Amount, r.Simulated); err != nil {
			return measured{}, err
		}
	}
	if r.Managed.GT(r.Shares) {
		return measured{}, errorsmod.Wrapf(pledgeway.ErrState, "the shares of pool %s do not add up", pool.Id)
	}
	if !values[0].IsPositive() || !values[1].IsPositive() || !r.Shares.IsPositive() {
		return measured{depth: sdkmath.ZeroInt(), share: sdkmath.ZeroInt(), gapBps: types.BasisPoints}, nil
	}
	root := lptypes.Invariant(r.Reserves[0].Amount, r.Reserves[1].Amount)
	m := measured{
		depth:  liquidity.Part(liquidity.FairValue(values[0], values[1]), r.Shares.Sub(r.Managed), r.Shares),
		gapBps: sdkmath.MinInt(liquidity.Divergence(values[0], values[1]), sdkmath.NewInt(types.BasisPoints)).Uint64(),
		share:  sdkmath.NewIntFromBigInt(root.Quo(root, r.Shares.BigInt())),
	}
	if m.depth.GT(maxAmount) {
		return measured{}, errorsmod.Wrapf(pledgeway.ErrState, "pool %s is worth an impossible amount", pool.Id)
	}
	return m, nil
}
