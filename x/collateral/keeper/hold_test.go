package keeper_test

import (
	"errors"
	"math/rand"
	"testing"
	"time"

	"cosmossdk.io/log/v2"
	sdkmath "cosmossdk.io/math"
	codectestutil "github.com/cosmos/cosmos-sdk/codec/testutil"
	"github.com/cosmos/cosmos-sdk/runtime"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	authcodec "github.com/cosmos/cosmos-sdk/x/auth/codec"
	authkeeper "github.com/cosmos/cosmos-sdk/x/auth/keeper"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	vestingtypes "github.com/cosmos/cosmos-sdk/x/auth/vesting/types"
	bankkeeper "github.com/cosmos/cosmos-sdk/x/bank/keeper"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/stretchr/testify/require"

	custombank "github.com/terra-money/core/v2/x/bank/keeper"
	"github.com/terra-money/core/v2/x/collateral/keeper"
	"github.com/terra-money/core/v2/x/collateral/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

const (
	held1 = "acme/held1"
	held2 = "acme/held2"
	start = 1_000_000
)

// held is a fixture on the chain's own bank.
type held struct {
	*fixture
	accounts authkeeper.AccountKeeper
	coins    custombank.Keeper
}

// bareHeld is a keeper without state, over a bank that knows of holds or not.
func bareHeld(t *testing.T, enforced bool) held {
	t.Helper()
	keys := storetypes.NewKVStoreKeys(types.StoreKey, "bank", "policy", "acc")
	cdc := codectestutil.CodecOptions{}.NewCodec()
	authtypes.RegisterInterfaces(cdc.InterfaceRegistry())
	vestingtypes.RegisterInterfaces(cdc.InterfaceRegistry())

	h := held{fixture: &fixture{T: t, keys: keys, guard: &fakeGuard{}}}
	h.ctx = testutil.DefaultContextWithKeys(keys, nil, nil).WithBlockHeight(10).WithBlockTime(time.Unix(1_000, 0))
	h.accounts = authkeeper.NewAccountKeeper(cdc, runtime.NewKVStoreService(keys["acc"]), authtypes.ProtoBaseAccount, map[string][]string{
		"mint": {authtypes.Minter}, types.ModuleName: nil, authtypes.FeeCollectorName: nil, stakingtypes.BondedPoolName: {authtypes.Burner, authtypes.Staking},
	}, authcodec.NewBech32Codec("cosmos"), "cosmos", gov)
	store, no := runtime.NewKVStoreService(keys["bank"]), map[string]bool{addr(blocked).String(): true}
	h.coins = custombank.NewBaseKeeper(cdc, store, h.accounts, no, gov, log.NewNopLogger())
	if enforced {
		wrapped := keeper.HoldAccounts(h.accounts, runtime.NewKVStoreService(keys[types.StoreKey]))
		h.coins.BaseKeeper = bankkeeper.NewBaseKeeper(cdc, store, wrapped, no, gov, log.NewNopLogger())
	}
	require.NoError(t, h.coins.SetParams(h.ctx, banktypes.DefaultParams()))
	h.policy = newFakePolicy(runtime.NewKVStoreService(keys["policy"]))
	h.k = keeper.NewKeeper(cdc, runtime.NewKVStoreService(keys[types.StoreKey]), h.coins, h.policy, openRisk{}, gov)
	h.k.RegisterHandler(expected.HandlerFund, h.guard)
	h.msg, h.query = keeper.NewMsgServerImpl(h.k), keeper.NewQueryServerImpl(h.k)
	return h
}

// newHeld has two hold vaults of one owner, and an escrow vault.
func newHeld(t *testing.T) held {
	t.Helper()
	h := bareHeld(t, true)
	h.start()
	return h
}

func (h held) start() {
	h.Helper()
	g := types.DefaultGenesis()
	g.Params.HoldDenoms = []string{usd}
	require.NoError(h, h.k.InitGenesis(h.ctx, *g))
	h.give(owner, start)
	h.give(funder, start)
	h.ok(h.msg.CreateVault(h.ctx, h.heldVault(held1)))
	h.ok(h.msg.CreateVault(h.ctx, h.heldVault(held2)))
	h.ok(h.msg.CreateVault(h.ctx, h.vaultMsg()))
}

func (h held) give(to string, amount int64) {
	h.Helper()
	require.NoError(h, h.coins.MintCoins(h.ctx, "mint", sdk.NewCoins(coin(amount))))
	require.NoError(h, h.coins.SendCoinsFromModuleToAccount(h.ctx, "mint", addr(to), sdk.NewCoins(coin(amount))))
}

func (h held) heldVault(id string) *types.MsgCreateVault {
	m := h.vaultMsg()
	m.Id, m.Backend, m.Funders, m.Denoms = id, types.Backend_BACKEND_HOLD, nil, []string{usd}
	return m
}

func (h held) put(vault string, amount int64) (any, error) {
	return h.msg.Deposit(h.ctx, &types.MsgDeposit{Depositor: owner, OperationId: h.op(), Vault: vault, Amount: coin(amount)})
}

func (h held) take(vault, to string, amount int64) (any, error) {
	return h.msg.Withdraw(h.ctx, &types.MsgWithdraw{Signer: owner, OperationId: h.op(), Vault: vault, Amount: coin(amount), Recipient: to})
}

func (h held) reserve(id, vault string, amount int64) (any, error) {
	m := h.reserveMsg(id, amount)
	m.Vault = vault
	return h.msg.Reserve(h.ctx, m)
}

func (h held) consume(id, vault, op string, amount int64) (any, error) {
	r := h.consumeReq(id, op, amount)
	r.Vault = vault
	return h.k.Consume(h.ctx, r)
}

func (h held) has(a string) int64 { return h.coins.GetBalance(h.ctx, addr(a), usd).Amount.Int64() }

func (h held) free(a string) int64 { return h.coins.SpendableCoin(h.ctx, addr(a), usd).Amount.Int64() }

// debits are the ways coins leave an account.
func (h held) debits() map[string]func(ctx sdk.Context, amount int64) error {
	from, to := addr(owner), addr(stranger)
	one := func(amount int64) sdk.Coins { return sdk.NewCoins(coin(amount)) }
	return map[string]func(sdk.Context, int64) error{
		"send": func(ctx sdk.Context, a int64) error { return h.coins.SendCoins(ctx, from, to, one(a)) },
		"module": func(ctx sdk.Context, a int64) error {
			return h.coins.SendCoinsFromAccountToModule(ctx, from, authtypes.FeeCollectorName, one(a))
		},
		"message": func(ctx sdk.Context, a int64) error {
			_, err := custombank.NewMsgServerImpl(h.coins).Send(ctx, banktypes.NewMsgSend(from, to, one(a)))
			return err
		},
		"multi-send": func(ctx sdk.Context, a int64) error {
			if a < 2 {
				return h.coins.SendCoins(ctx, from, to, one(a))
			}
			return h.coins.InputOutputCoins(ctx, banktypes.NewInput(from, one(a)), []banktypes.Output{
				banktypes.NewOutput(to, one(a/2)), banktypes.NewOutput(addr(supplier), one(a-a/2)),
			})
		},
		"delegation": func(ctx sdk.Context, a int64) (err error) {
			defer func() {
				if r := recover(); r != nil {
					err = r.(error)
				}
			}()
			return h.coins.DelegateCoinsFromAccountToModule(ctx, from, stakingtypes.BondedPoolName, one(a))
		},
	}
}

// try keeps the writes of do only when it succeeds, as a transaction does.
func (h held) try(do func(sdk.Context, int64) error, amount int64) error {
	ctx, write := h.ctx.CacheContext()
	err := do(ctx, amount)
	if err == nil {
		write()
	}
	return err
}

func TestHoldIsEnforcedOnEveryDebit(t *testing.T) {
	names := []string{"send", "module", "message", "multi-send", "delegation"}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			h := newHeld(t)
			debit := h.debits()[name]
			h.ok(h.put(held1, 300_000))
			h.ok(h.put(held2, 200_000))
			h.ok(h.reserve("acme/a", held1, 300_000))
			require.EqualValues(t, start, h.has(owner), "the funds stay in the account")
			require.EqualValues(t, 500_000, h.free(owner))

			before := h.dump()
			require.Error(t, h.try(debit, 500_001))
			require.Equal(t, before, h.dump())
			require.NoError(t, h.try(debit, 499_999))
			require.Error(t, h.try(debit, 2))
			require.NoError(t, h.try(debit, 1))
			h.sound()

			// Releasing one hold does not free the other.
			h.ok(h.msg.Release(h.ctx, &types.MsgRelease{Owner: owner, Reservation: "acme/a"}))
			require.Error(t, h.try(debit, 1), "a released reservation returns to its vault")
			h.ok(h.take(held1, owner, 300_000))
			require.EqualValues(t, 300_000, h.free(owner))
			require.Error(t, h.try(debit, 300_001))
			require.NoError(t, h.try(debit, 300_000))
			h.sound()
		})
	}
}

func TestHoldPaysFromTheAccount(t *testing.T) {
	h := newHeld(t)
	h.ok(h.put(held1, 1_000))
	h.ok(h.put(held2, start-1_000))
	require.Zero(t, h.free(owner))
	h.ok(h.reserve("acme/a", held1, 600))
	h.refused(pledgeway.ErrInsufficient, func() (any, error) { return h.reserve("acme/b", held1, 401) })
	h.refused(pledgeway.ErrInsufficient, func() (any, error) { return h.take(held1, stranger, 401) })
	h.ok(h.consume("acme/a", held1, "pay", 600))
	h.ok(h.consume("acme/a", held1, "pay", 600))
	require.EqualValues(t, 600, h.has(supplier), "a retry pays nothing")
	require.EqualValues(t, start-600, h.has(owner))
	require.Zero(t, h.free(owner))
	h.ok(h.take(held1, stranger, 400))
	require.EqualValues(t, 400, h.has(stranger))
	h.refused(nil, func() (any, error) { return h.take(held2, blocked, 1) })
	require.Zero(t, h.coins.GetBalance(h.ctx, escrow, usd).Amount.Int64())
}

func TestHoldDeposits(t *testing.T) {
	h := newHeld(t)
	h.refused(pledgeway.ErrUnauthorized, func() (any, error) {
		return h.msg.Deposit(h.ctx, &types.MsgDeposit{Depositor: funder, OperationId: "x", Vault: held1, Amount: coin(1)})
	})
	h.ok(h.put(held1, start-10))
	h.refused(pledgeway.ErrInsufficient, func() (any, error) { return h.put(held2, 11) })
	h.refused(nil, func() (any, error) { return h.put(vault, 11) }) // nor into escrow

	m := h.heldVault("acme/held3")
	m.Funders = []string{funder}
	h.refused(nil, func() (any, error) { return h.msg.CreateVault(h.ctx, m) })
	m = h.heldVault("acme/held3")
	m.Denoms = []string{usd, "other"}
	h.refused(pledgeway.ErrNotAllowed, func() (any, error) { return h.msg.CreateVault(h.ctx, m) })

	// Taking the denom off the list stops new holds and nothing else.
	h.ok(h.msg.UpdateParams(h.ctx, &types.MsgUpdateParams{Authority: gov, Params: types.DefaultParams()}))
	h.refused(pledgeway.ErrNotAllowed, func() (any, error) { return h.put(held1, 1) })
	h.refused(pledgeway.ErrNotAllowed, func() (any, error) { return h.msg.CreateVault(h.ctx, h.heldVault("acme/held3")) })
	require.EqualValues(t, 10, h.free(owner))
	h.ok(h.take(held1, stranger, 5))
}

func TestHoldNeedsABankThatEnforcesIt(t *testing.T) {
	h := bareHeld(t, false)
	h.start()
	h.refused(pledgeway.ErrNotAllowed, func() (any, error) { return h.put(held1, 1) })
}

func TestHoldAndVestingAddUp(t *testing.T) {
	h := newHeld(t)
	base := h.accounts.GetAccount(h.ctx, addr(owner)).(*authtypes.BaseAccount)
	vesting, err := vestingtypes.NewDelayedVestingAccount(base, sdk.NewCoins(coin(400_000)), 5_000)
	require.NoError(t, err)
	h.accounts.SetAccount(h.ctx, vesting)
	h.refused(pledgeway.ErrInsufficient, func() (any, error) { return h.put(held1, 600_001) })
	h.ok(h.put(held1, 500_000))
	require.EqualValues(t, 100_000, h.free(owner))
	require.Error(t, h.try(h.debits()["send"], 100_001))

	// Unvested coins can be delegated, held ones cannot.
	require.NoError(t, h.try(h.debits()["delegation"], 400_000))
	stored, ok := h.accounts.GetAccount(h.ctx, addr(owner)).(*vestingtypes.DelayedVestingAccount)
	require.True(t, ok, "the account itself is stored")
	require.EqualValues(t, 400_000, stored.DelegatedVesting.AmountOf(usd).Int64())
	require.EqualValues(t, 100_000, h.free(owner))
	require.Error(t, h.try(h.debits()["delegation"], 100_001))
	h.ctx = h.ctx.WithBlockTime(time.Unix(6_000, 0))
	require.EqualValues(t, 100_000, h.free(owner), "a hold outlasts the vesting schedule")
	h.sound()
}

func TestHoldGenesis(t *testing.T) {
	h := newHeld(t)
	h.ok(h.put(held1, 300))
	h.ok(h.put(held2, 200))
	h.ok(h.reserve("acme/a", held1, 100))
	h.ok(h.msg.UpdateParams(h.ctx, &types.MsgUpdateParams{Authority: gov, Params: types.DefaultParams()}))
	g, err := h.k.ExportGenesis(h.ctx)
	require.NoError(t, err)

	next := bareHeld(t, true)
	next.give(owner, 499)
	before := next.dump()
	require.Error(t, next.k.InitGenesis(next.ctx, *g), "one coin short of what is held")
	require.Equal(t, before, next.dump())
	next.give(owner, 2)
	require.NoError(t, next.k.InitGenesis(next.ctx, *g))
	next.sound()
	again, err := next.k.ExportGenesis(next.ctx)
	require.NoError(t, err)
	require.Equal(t, g, again)
	require.EqualValues(t, 1, next.free(owner))
	require.Error(t, next.try(next.debits()["send"], 2))
	next.ok(next.consume("acme/a", held1, "pay", 100))
	require.EqualValues(t, 100, next.has(supplier))
}

func TestHoldRandomised(t *testing.T) {
	for seed := range int64(8) {
		r := rand.New(rand.NewSource(seed))
		h := newHeld(t)
		names := []string{"send", "module", "message", "multi-send", "delegation"}
		vaults := []string{held1, held2}
		credited, balance := map[string]int64{}, int64(start)
		reserved := map[string]int64{}
		type reservation struct {
			id, vault string
			amount    int64
		}
		var open []reservation
		for step := range 250 {
			v, amount := vaults[r.Intn(2)], 1+r.Int63n(start/3)
			total := credited[held1] + credited[held2]
			switch r.Intn(6) {
			case 0:
				if ctx, write := h.ctx.CacheContext(); true {
					_, err := h.msg.Deposit(ctx, &types.MsgDeposit{Depositor: owner, OperationId: h.op(), Vault: v, Amount: coin(amount)})
					require.Equal(t, amount <= balance-total, err == nil, "%v", err)
					if err == nil {
						write()
						credited[v] += amount
					}
				}
			case 1:
				_, err := h.take(v, stranger, amount)
				require.Equal(t, amount <= credited[v]-reserved[v], err == nil, "%v", err)
				if err == nil {
					credited[v] -= amount
					balance -= amount
				}
			case 2:
				id := "acme/r" + sdkmath.NewInt(int64(step)).String()
				_, err := h.reserve(id, v, amount)
				require.Equal(t, amount <= credited[v]-reserved[v], err == nil, "%v", err)
				if err == nil {
					reserved[v] += amount
					open = append(open, reservation{id, v, amount})
				}
			case 3:
				if len(open) == 0 {
					continue
				}
				o := open[0]
				open = open[1:]
				if r.Intn(2) == 0 {
					h.ok(h.consume(o.id, o.vault, "pay", o.amount))
					credited[o.vault] -= o.amount
					balance -= o.amount
				} else {
					h.ok(h.msg.Release(h.ctx, &types.MsgRelease{Owner: owner, Reservation: o.id}))
				}
				reserved[o.vault] -= o.amount
			case 4:
				err := h.try(h.debits()[names[r.Intn(len(names))]], amount)
				require.Equal(t, amount <= balance-total, err == nil, "%v", err)
				if err == nil {
					balance -= amount
				}
			case 5:
				h.give(owner, amount)
				balance += amount
			}
			require.Equal(t, balance, h.has(owner))
			require.Equal(t, balance-credited[held1]-credited[held2], h.free(owner))
			h.sound()
		}
	}
}

func TestHoldAccountsPassesOthersThrough(t *testing.T) {
	h := newHeld(t)
	accounts := keeper.HoldAccounts(h.accounts, runtime.NewKVStoreService(h.keys[types.StoreKey]))
	require.True(t, accounts.GetAccount(h.ctx, addr(executor)) == nil, "no account is a plain nil")
	require.Equal(t, h.accounts.GetAccount(h.ctx, addr(funder)), accounts.GetAccount(h.ctx, addr(funder)))
	h.ok(h.put(held1, 1))
	account := accounts.GetAccount(h.ctx, addr(owner))
	accounts.SetAccount(h.ctx, account)
	require.IsType(t, &authtypes.BaseAccount{}, h.accounts.GetAccount(h.ctx, addr(owner)))
	err := h.try(h.debits()["delegation"], start)
	require.True(t, errors.Is(err, sdkerrors.ErrInsufficientFunds), "%v", err)
}
