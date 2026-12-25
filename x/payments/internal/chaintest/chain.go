// Package chaintest gives tests the module on a chain of real keepers.
package chaintest

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"testing"
	"time"

	"cosmossdk.io/collections"
	corestore "cosmossdk.io/core/store"
	sdkmath "cosmossdk.io/math"
	codectestutil "github.com/cosmos/cosmos-sdk/codec/testutil"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	"github.com/cosmos/cosmos-sdk/runtime"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/stretchr/testify/require"

	collateralkeeper "github.com/terra-money/core/v2/x/collateral/keeper"
	collateral "github.com/terra-money/core/v2/x/collateral/types"
	intentskeeper "github.com/terra-money/core/v2/x/intents/keeper"
	intents "github.com/terra-money/core/v2/x/intents/types"
	operationalriskkeeper "github.com/terra-money/core/v2/x/operationalrisk/keeper"
	operationalrisk "github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/payments/keeper"
	"github.com/terra-money/core/v2/x/payments/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	policykeeper "github.com/terra-money/core/v2/x/policy/keeper"
	policy "github.com/terra-money/core/v2/x/policy/types"
)

// The chain's fixed names.
const (
	ChainID = "Pledgeway-1"
	USD     = "utestusd"
	Vault   = "buyer/main"
	Budget  = "buyer/reports"
	PayType = "desk/x402-exact"
)

var stores = []string{types.StoreKey, intents.StoreKey, collateral.StoreKey, policy.StoreKey, operationalrisk.StoreKey, "bank"}

// Account is a test account.
type Account struct {
	Key  *secp256k1.PrivKey
	Addr string
}

// NewAccount makes the account of a name.
func NewAccount(name string) Account {
	key := secp256k1.GenPrivKeyFromSecret([]byte(name))
	return Account{key, sdk.AccAddress(key.PubKey().Address()).String()}
}

// The accounts of a payment.
var (
	Payer    = NewAccount("payer")
	Service  = NewAccount("service")
	Desk     = NewAccount("desk")
	Relay    = NewAccount("relay")
	Relay2   = NewAccount("relay2")
	Stranger = NewAccount("stranger")
	Guardian = NewAccount("guardian")
	Recovery = NewAccount("recovery")
	Gov      = NewAccount("gov").Addr

	ErrBank = errors.New("bank send failed")
)

func address(s string) sdk.AccAddress { return sdk.MustAccAddressFromBech32(s) }

// Bank is the only fake. It keeps balances in its own store, so that a cached
// context discards them as it does the real bank's.
type Bank struct {
	expected.Bank
	Balances collections.Map[string, sdkmath.Int]
	// Sends counts the transfers.
	Sends   collections.Sequence
	Fail    error
	Blocked string
	// Hook runs within every transfer.
	Hook func(sdk.Context)
}

func newBank(store corestore.KVStoreService) *Bank {
	sb := collections.NewSchemaBuilder(store)
	b := &Bank{
		Balances: collections.NewMap(sb, collections.NewPrefix(1), "balances", collections.StringKey, sdk.IntValue),
		Sends:    collections.NewSequence(sb, collections.NewPrefix(2), "sends"),
	}
	if _, err := sb.Build(); err != nil {
		panic(err)
	}
	return b
}

func (b *Bank) GetBalance(ctx context.Context, a sdk.AccAddress, denom string) sdk.Coin {
	v, err := b.Balances.Get(ctx, a.String())
	if err != nil {
		v = sdkmath.ZeroInt()
	}
	return sdk.NewCoin(denom, v)
}
func (b *Bank) BlockedAddr(a sdk.AccAddress) bool                     { return a.String() == b.Blocked }
func (b *Bank) IsSendEnabledCoins(context.Context, ...sdk.Coin) error { return nil }

func (b *Bank) move(ctx context.Context, from, to sdk.AccAddress, amount sdk.Coins) error {
	c := amount[0]
	if b.GetBalance(ctx, from, c.Denom).IsLT(c) {
		return errors.New("insufficient funds")
	}
	if err := errors.Join(b.Balances.Set(ctx, from.String(), b.GetBalance(ctx, from, c.Denom).Sub(c).Amount),
		b.Balances.Set(ctx, to.String(), b.GetBalance(ctx, to, c.Denom).Add(c).Amount)); err != nil {
		return err
	}
	if _, err := b.Sends.Next(ctx); err != nil {
		return err
	}
	if b.Hook != nil {
		b.Hook(sdk.UnwrapSDKContext(ctx))
	}
	return b.Fail
}

func (b *Bank) SendCoinsFromAccountToModule(ctx context.Context, from sdk.AccAddress, module string, amt sdk.Coins) error {
	return b.move(ctx, from, authtypes.NewModuleAddress(module), amt)
}

func (b *Bank) SendCoinsFromModuleToAccount(ctx context.Context, module string, to sdk.AccAddress, amt sdk.Coins) error {
	return b.move(ctx, authtypes.NewModuleAddress(module), to, amt)
}

// Chain runs the real policy, collateral and intents keepers around the
// module, over a bank that can fail.
type Chain struct {
	*testing.T
	Ctx     sdk.Context
	keys    map[string]*storetypes.KVStoreKey
	Bank    *Bank
	Policy  *policykeeper.Keeper
	Vaults  *collateralkeeper.Keeper
	Intents *intentskeeper.Keeper
	Keeper  *keeper.Keeper
	Msg     types.MsgServer
	Query   types.QueryServer
	Nonces  int
}

// Bare is a set of keepers without state.
func Bare(t *testing.T) *Chain {
	t.Helper()
	f := &Chain{T: t, keys: storetypes.NewKVStoreKeys(stores...)}
	f.Ctx = testutil.DefaultContextWithKeys(f.keys, nil, nil).
		WithChainID(ChainID).WithBlockHeight(10).WithBlockTime(time.Unix(1_000, 0)).WithTxBytes([]byte("tx"))
	f.Wire()
	return f
}

// Wire builds the keepers over the stores there are, as a restart does.
func (f *Chain) Wire() {
	cdc := codectestutil.CodecOptions{}.NewCodec()
	at := func(name string) corestore.KVStoreService { return runtime.NewKVStoreService(f.keys[name]) }
	f.Bank = newBank(at("bank"))
	f.Policy = policykeeper.NewKeeper(cdc, at(policy.StoreKey), Gov)
	f.Intents = intentskeeper.NewKeeper(cdc, at(intents.StoreKey), f.Policy, Gov)
	f.Vaults = collateralkeeper.NewKeeper(cdc, at(collateral.StoreKey), f.Bank, f.Policy,
		operationalriskkeeper.NewKeeper(cdc, at(operationalrisk.StoreKey), f.Policy, Gov).For(collateral.ModuleName, 1), Gov)
	f.Keeper = keeper.NewKeeper(cdc, at(types.StoreKey), f.Policy, f.Vaults, f.Intents, Gov)
	f.Intents.RegisterHandler(expected.HandlerSettle, f.Keeper.SettleHandler())
	f.Vaults.RegisterHandler(expected.HandlerSettle, f.Keeper)
	f.Msg, f.Query = keeper.NewMsgServerImpl(f.Keeper), keeper.NewQueryServerImpl(f.Keeper)
}

// New has a payer whose vault reserves 100 for the service.
func New(t *testing.T) *Chain {
	t.Helper()
	f := Bare(t)
	require.NoError(t, f.Policy.InitGenesis(f.Ctx, *policy.DefaultGenesis()))
	require.NoError(t, f.Intents.InitGenesis(f.Ctx, *intents.DefaultGenesis()))
	require.NoError(t, f.Vaults.InitGenesis(f.Ctx, *collateral.DefaultGenesis()))
	require.NoError(t, f.Keeper.InitGenesis(f.Ctx, *types.DefaultGenesis()))

	names := policykeeper.NewMsgServerImpl(f.Policy)
	for name, owner := range map[string]Account{"buyer": Payer, "desk": Desk, "seller": Service} {
		_, err := names.CreateNamespace(f.Ctx, &policy.MsgCreateNamespace{Owner: owner.Addr, Name: name})
		require.NoError(t, err)
	}
	_, err := f.Intents.RegisterType(f.Ctx, &intents.MsgRegisterType{
		Publisher: Desk.Addr, Name: PayType, Version: 1, Schema: types.IntentSchema, Handler: expected.HandlerSettle, FillRule: intents.FillRule_FILL_RULE_EXACT,
	})
	require.NoError(t, err)
	f.Fund(Payer, Vault, Budget, Service.Addr, 1_000, 100)
	return f
}

// Fund gives an account a new vault with one reservation.
func (f *Chain) Fund(owner Account, vault, reservation, payee string, deposit, reserve int64) {
	f.Helper()
	require.NoError(f, f.Bank.Balances.Set(f.Ctx, owner.Addr, f.Bank.GetBalance(f.Ctx, address(owner.Addr), USD).Amount.AddRaw(deposit)))
	m := collateralkeeper.NewMsgServerImpl(f.Vaults)
	_, err := m.CreateVault(f.Ctx, &collateral.MsgCreateVault{
		Owner: owner.Addr, Id: vault, Denoms: []string{USD}, Handlers: []string{expected.HandlerSettle, "other"}, Backend: collateral.Backend_BACKEND_ESCROW,
	})
	require.NoError(f, err)
	_, err = m.Deposit(f.Ctx, &collateral.MsgDeposit{Depositor: owner.Addr, OperationId: "fund-" + pledgeway.HashHex([]byte(reservation))[:8], Vault: vault, Amount: sdk.NewInt64Coin(USD, deposit)})
	require.NoError(f, err)
	require.NoError(f, f.Reserve(owner, vault, reservation, payee, reserve))
}

// Reserve sets an amount aside for a payee.
func (f *Chain) Reserve(owner Account, vault, reservation, payee string, amount int64) error {
	return f.Vaults.Reserve(f.Ctx, &collateral.MsgReserve{
		Signer: owner.Addr, Id: reservation, Vault: vault, Amount: sdk.NewInt64Coin(USD, amount), Beneficiary: payee,
		Purpose: "x402", Handler: expected.HandlerSettle, Expires: pledgeway.Deadline{Height: 1_000}, AllowPartial: true,
	})
}

// Charge is a service's offer of a report for ten units.
func Charge(id string) types.Charge {
	return types.Charge{
		ChainId: ChainID, Payee: Service.Addr, Id: id, Scheme: types.SchemeExact, Denom: USD, Amount: sdkmath.NewInt(10),
		ResourceHash: pledgeway.Hash([]byte("GET /report")), Expires: pledgeway.Deadline{UnixTime: 2_000},
	}
}

// Payload pays a charge from the payer's reservation.
func Payload(c types.Charge) types.SettlePayload {
	return types.SettlePayload{Charge: c, Vault: Vault, Reservation: Budget}
}

// Doc is an intent with a new nonce.
func (f *Chain) Doc(by Account, s types.SettlePayload) intents.IntentDoc {
	f.Helper()
	f.Nonces++
	b, err := s.Marshal()
	require.NoError(f, err)
	return intents.IntentDoc{
		ChainId: ChainID, Type: PayType, TypeVersion: 1, SchemaHash: pledgeway.Hash([]byte(types.IntentSchema)),
		Principal: by.Addr, Nonce: fmt.Sprintf("n-%d", f.Nonces), Deadline: pledgeway.Deadline{UnixTime: 1_900},
		Denom: s.Charge.Denom, Quantity: s.Charge.Amount, Payload: b,
	}
}

// Sign authorizes doc with by's key, for sender to submit.
func (f *Chain) Sign(by, sender Account, doc intents.IntentDoc) *types.MsgSettlePayment {
	f.Helper()
	b, _, err := doc.SigningBytes()
	require.NoError(f, err)
	signature, err := by.Key.Sign(b)
	require.NoError(f, err)
	return &types.MsgSettlePayment{Submitter: sender.Addr, Doc: doc, PublicKey: by.Key.PubKey().Bytes(), Signature: signature}
}

// Authorized is the payer's signed payment of a charge, sent by the relay.
func (f *Chain) Authorized(c types.Charge) *types.MsgSettlePayment {
	f.Helper()
	return f.Sign(Payer, Relay, f.Doc(Payer, Payload(c)))
}

// Settle sends a settlement.
func (f *Chain) Settle(m *types.MsgSettlePayment) (*types.MsgSettlePaymentResponse, error) {
	return f.Msg.SettlePayment(f.Ctx, m)
}

// Balance is what an account holds outside its vaults.
func (f *Chain) Balance(a string) int64 {
	return f.Bank.GetBalance(f.Ctx, address(a), USD).Amount.Int64()
}

// Sent is the number of transfers so far.
func (f *Chain) Sent() uint64 {
	n, err := f.Bank.Sends.Peek(f.Ctx)
	require.NoError(f, err)
	return n
}

// Status is that of one of the service's charges.
func (f *Chain) Status(id string) types.PaymentStatus {
	f.Helper()
	res, err := f.Query.Payment(f.Ctx, &types.QueryPaymentRequest{Payee: Service.Addr, ChargeId: id})
	require.NoError(f, err)
	return res.Status
}

// Dump lists every key and value of every store.
func (f *Chain) Dump() []string {
	var out []string
	for _, name := range stores {
		it := f.Ctx.KVStore(f.keys[name]).Iterator(nil, nil)
		for ; it.Valid(); it.Next() {
			out = append(out, name+" "+hex.EncodeToString(it.Key())+"="+hex.EncodeToString(it.Value()))
		}
		require.NoError(f, it.Close())
	}
	return out
}

// Refused requires that do fails with want and leaves every store and the
// events as they were, although the context is not discarded.
func (f *Chain) Refused(want error, do func() error) {
	f.Helper()
	before, events := f.Dump(), len(f.Ctx.EventManager().Events())
	err := do()
	require.Error(f, err)
	if want != nil {
		require.ErrorIs(f, err, want)
	}
	require.Equal(f, before, f.Dump(), "a refused operation left writes behind")
	require.Len(f, f.Ctx.EventManager().Events(), events)
}
