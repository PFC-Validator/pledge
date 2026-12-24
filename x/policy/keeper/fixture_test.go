package keeper_test

import (
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/runtime"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/pledgeway/expected"
	"github.com/terra-money/core/v2/x/policy/keeper"
	"github.com/terra-money/core/v2/x/policy/types"
)

const (
	usd   = "uusd"
	vault = "acme/vault"
	allow = types.Outcome_OUTCOME_ALLOW
	hold  = types.Outcome_OUTCOME_HOLD
	deny  = types.Outcome_OUTCOME_DENY
	src   = types.Direction_DIRECTION_SOURCE
	dst   = types.Direction_DIRECTION_DESTINATION
)

func addr(name string) string {
	b := make([]byte, 20)
	copy(b, name)
	return sdk.AccAddress(b).String()
}

var (
	gov      = addr("gov")
	owner    = addr("owner")
	guardian = addr("guardian")
	rec1     = addr("rec1")
	rec2     = addr("rec2")
	rec3     = addr("rec3")
	agent    = addr("agent")
	agent2   = addr("agent2")
	supplier = addr("supplier")
	stranger = addr("stranger")
)

type fixture struct {
	*require.Assertions
	t   *testing.T
	ctx sdk.Context
	cdc codec.Codec
	k   *keeper.Keeper
	msg types.MsgServer
	qry types.QueryServer
}

// newFixture has namespace "acme" and its vault, owned by owner, at height 100.
func newFixture(t *testing.T) *fixture {
	f := emptyFixture(t)
	f.NoError(f.k.InitGenesis(f.ctx, *types.DefaultGenesis()))
	f.namespace("acme")
	f.NoError(f.claim(vault, owner))
	return f
}

func emptyFixture(t *testing.T) *fixture {
	t.Helper()
	key := storetypes.NewKVStoreKey(types.StoreKey)
	cdc := codec.NewProtoCodec(codectypes.NewInterfaceRegistry())
	k := keeper.NewKeeper(cdc, runtime.NewKVStoreService(key), gov)
	ctx := testutil.DefaultContext(key, storetypes.NewTransientStoreKey("t")).
		WithBlockHeight(100).WithBlockTime(time.Unix(1_800_000_000, 0))
	return &fixture{require.New(t), t, ctx, cdc, k, keeper.NewMsgServerImpl(k), keeper.NewQueryServerImpl(k)}
}

func (f *fixture) advance(blocks int64) { f.ctx = f.ctx.WithBlockHeight(f.ctx.BlockHeight() + blocks) }

func (f *fixture) claim(scope, who string) error {
	return f.k.ClaimScope(f.ctx, scope, sdk.MustAccAddressFromBech32(who))
}

func (f *fixture) namespace(name string) {
	_, err := f.msg.CreateNamespace(f.ctx, &types.MsgCreateNamespace{Owner: owner, Name: name})
	f.NoError(err)
}

// rules are the vault's usual rules: two of three recovery members, ten
// blocks, and two agents.
func rules() types.Rules {
	return types.Rules{
		Scope: vault, Admin: owner, Guardian: guardian,
		Recovery: []string{rec1, rec2, rec3}, RecoveryThreshold: 2, RelaxationDelayBlocks: 10,
		Grants:                    []types.Grant{grant(agent, 0), grant(agent2, 0)},
		Budgets:                   []types.Budget{budget(10_000, 100)},
		BeneficiaryCooldownBlocks: 10,
	}
}

func grant(principal string, limit int64) types.Grant {
	return types.Grant{Principal: principal, Actions: []string{expected.ActionConsume}, MaxAmount: sdkmath.NewInt(limit)}
}

func budget(capacity, refill int64) types.Budget {
	return types.Budget{Denom: usd, Capacity: sdkmath.NewInt(capacity), RefillPerBlock: sdkmath.NewInt(refill)}
}

func (f *fixture) setRules(signer string, r types.Rules) error {
	_, err := f.msg.SetRules(f.ctx, &types.MsgSetRules{Signer: signer, Rules: r})
	return err
}

func (f *fixture) with(change func(*types.Rules)) {
	r := rules()
	if change != nil {
		change(&r)
	}
	f.NoError(f.setRules(owner, r))
}

func action(principal string, amount int64, operation string) types.Action {
	return types.Action{
		Scope: vault, Action: expected.ActionConsume, Principal: principal, Signer: principal,
		Denom: usd, Amount: sdkmath.NewInt(amount), Recipient: supplier, Operation: operation,
	}
}

func (f *fixture) decide(a types.Action) types.Decision {
	d, err := f.k.Evaluate(f.ctx, a)
	f.NoError(err)
	return d
}

func (f *fixture) expect(a types.Action, outcome types.Outcome, reasons ...string) {
	d := f.decide(a)
	f.Equal(outcome, d.Outcome, d.Reasons)
	f.ElementsMatch(reasons, d.Reasons)
}

func (f *fixture) bucket() (available, reserved int64) {
	r, err := f.qry.Budget(f.ctx, &types.QueryBudgetRequest{Scope: vault, Denom: usd})
	f.NoError(err)
	return r.Budget.Available.Int64(), r.Budget.Reserved.Int64()
}

func (f *fixture) expectBucket(available, reserved int64) {
	a, r := f.bucket()
	f.Equal([2]int64{available, reserved}, [2]int64{a, r})
}

func (f *fixture) pause(signer, name string) error {
	_, err := f.msg.Pause(f.ctx, &types.MsgPause{Signer: signer, Scope: vault, Action: name, Reason: "INC-1"})
	return err
}

func (f *fixture) block(signer, wallet string, d types.Direction) error {
	_, err := f.msg.BlockWallet(f.ctx, &types.MsgBlockWallet{Signer: signer, Scope: vault, Address: wallet, Direction: d, Reason: "INC-1"})
	return err
}

func (f *fixture) request(signer string, r types.Relaxation) (uint64, error) {
	res, err := f.msg.RequestRelaxation(f.ctx, &types.MsgRequestRelaxation{Signer: signer, Scope: vault, Relaxation: r})
	if err != nil {
		return 0, err
	}
	return res.ChangeId, nil
}

func (f *fixture) approve(signer string, id uint64) (bool, error) {
	res, err := f.msg.ApproveRelaxation(f.ctx, &types.MsgApproveRelaxation{Signer: signer, ChangeId: id})
	if err != nil {
		return false, err
	}
	return res.Applied, nil
}

// relax takes a relaxation through its quorum and delay.
func (f *fixture) relax(r types.Relaxation) {
	id, err := f.request(owner, r)
	f.NoError(err)
	_, err = f.approve(rec1, id)
	f.NoError(err)
	f.advance(10)
	applied, err := f.approve(rec2, id)
	f.NoError(err)
	f.True(applied)
}

func (f *fixture) addBeneficiary(signer, address string) error {
	_, err := f.msg.AddBeneficiary(f.ctx, &types.MsgAddBeneficiary{Signer: signer, Scope: vault, Address: address})
	return err
}

func (f *fixture) removeBeneficiary(signer, address string) error {
	_, err := f.msg.RemoveBeneficiary(f.ctx, &types.MsgRemoveBeneficiary{Signer: signer, Scope: vault, Address: address})
	return err
}

func (f *fixture) feed(id string, stale uint64) {
	_, err := f.msg.CreateFeed(f.ctx, &types.MsgCreateFeed{Signer: owner, Id: id, Publisher: agent, StaleAfterBlocks: stale})
	f.NoError(err)
}

func (f *fixture) publish(id string, sequence uint64, upserts []types.FeedEntry, removals ...string) error {
	_, err := f.msg.PublishFeed(f.ctx, &types.MsgPublishFeed{Publisher: agent, Id: id, Sequence: sequence, Upserts: upserts, Removals: removals})
	return err
}

func (f *fixture) events(name string) (n int) {
	for _, e := range f.ctx.EventManager().Events() {
		if e.Type == name {
			n++
		}
	}
	return n
}
