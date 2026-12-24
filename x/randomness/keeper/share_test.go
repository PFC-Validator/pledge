package keeper_test

import (
	"fmt"
	"math/rand"
	"slices"
	"testing"

	"cosmossdk.io/collections"
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/runtime"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/query"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/randomness/beacon"
	"github.com/terra-money/core/v2/x/randomness/keeper"
	"github.com/terra-money/core/v2/x/randomness/types"
	voteexttypes "github.com/terra-money/core/v2/x/voteext/types"
)

// owners is a policy with the one namespace "demo".
type owners struct{}

func (owners) NamespaceOwner(_ sdk.Context, namespace string) (sdk.AccAddress, error) {
	if namespace != "demo" {
		return nil, pledgeway.ErrNotFound
	}
	return sdk.MustAccAddressFromBech32(owner), nil
}

// fixture is one keeper, whose slot the test drives by hand.
type fixture struct {
	testing.TB
	k   *keeper.Keeper
	ctx sdk.Context
}

func newFixture(t testing.TB, g types.GenesisState, height int64) fixture {
	key := storetypes.NewKVStoreKey(types.StoreKey)
	cdc := codec.NewProtoCodec(codectypes.NewInterfaceRegistry())
	k := keeper.NewKeeper(cdc, runtime.NewKVStoreService(key), owners{}, funded{}, authority)
	ctx := testutil.DefaultContextWithDB(t, key, storetypes.NewTransientStoreKey("t")).Ctx.
		WithChainID(chainID).WithBlockHeight(height).WithBlockTime(at(height))
	require.NoError(t, k.InitGenesis(ctx, g))
	return fixture{t, k, ctx}
}

func (f fixture) at(height int64) fixture {
	f.ctx = f.ctx.WithBlockHeight(height).WithBlockTime(at(height)).WithEventManager(sdk.NewEventManager())
	require.NoError(f, f.k.BeginBlocker(f.ctx))
	return f
}

// request opens a round with a plain draw.
func (f fixture) request(name string) types.DrawRequest {
	r, _, err := f.k.Request(f.ctx, &types.MsgRequestRandomness{Requester: owner, Draw: "demo/" + name, InputCommitment: make([]byte, 32)})
	require.NoError(f, err)
	return r
}

// apply hands signed data of the previous height to the slot.
func (f fixture) apply(votes ...voteexttypes.Vote) {
	require.NoError(f, f.k.Slot().Apply(f.ctx, voteexttypes.Votes{Height: f.ctx.BlockHeight() - 1, TotalPower: 100, Votes: votes}))
}

func (f fixture) received(epoch, round uint64) []uint32 {
	res, err := keeper.NewQueryServerImpl(f.k).GetRound(f.ctx, &types.QueryGetRoundRequest{Epoch: epoch, Round: round})
	require.NoError(f, err)
	if res.Round.Status == ready {
		return res.Round.Contributors
	}
	return res.Received
}

func vote(t testing.TB, v *validator, shares ...types.Share) voteexttypes.Vote {
	data, err := (&types.BeaconSlot{Shares: shares}).Marshal()
	require.NoError(t, err)
	return voteexttypes.Vote{Validator: v.address(), Power: 1, Data: data}
}

// signed is a validator's share of any message, carried for a round.
func signed(t testing.TB, v *validator, epoch, round uint64, m types.RoundMessage) types.Share {
	b, err := v.keys.Sign(m.Epoch, m.SignBytes())
	require.NoError(t, err)
	return types.Share{Epoch: epoch, Round: round, Signature: b}
}

func TestOnlyFittingSharesCount(t *testing.T) {
	validators, files := newValidators(1, 1, 1, 1), map[*validator][]beacon.KeyFile{}
	one := give(t, "one", types.Epoch{Number: 1, ActivationHeight: 2, RoundInterval: 3}, 3, validators, files)
	two := give(t, "two", types.Epoch{Number: 2, ActivationHeight: 11, RoundInterval: 3}, 3, validators, files)
	stranger := newValidators(1, 1, 1, 1, 1)[4]
	stranger.keys = validators[0].keys
	g := *types.DefaultGenesis()
	g.Epochs = []types.Epoch{one, two}
	f := newFixture(t, g, 1).at(3)
	require.EqualValues(t, 1, f.request("a").Round)
	require.EqualValues(t, 2, f.at(6).request("b").Round)

	right := types.RoundMessage{ChainId: chainID, Epoch: 1, KeyId: one.KeyId, Round: 1}
	a, b, c := validators[0], validators[1], validators[2]
	good := signed(t, a, 1, 1, right)
	early := vote(t, a, good)

	// Shares signed at the cutoff or below it do not count, whatever they say.
	f.at(4).apply(early)
	f.at(5).apply(early)
	f.at(6).apply(early)
	require.Empty(t, f.received(1, 1))
	f = f.at(7)

	change := func(edit func(m *types.RoundMessage)) types.Share {
		m := right
		edit(&m)
		return signed(t, a, 1, 1, m)
	}
	secondKey := signed(t, a, 1, 1, types.RoundMessage{ChainId: chainID, Epoch: 2, KeyId: two.KeyId, Round: 1})
	for name, v := range map[string]voteexttypes.Vote{
		"foreign chain":           vote(t, a, change(func(m *types.RoundMessage) { m.ChainId = "Pledgeway-2" })),
		"foreign round":           vote(t, a, change(func(m *types.RoundMessage) { m.Round = 2 })),
		"foreign key":             vote(t, a, change(func(m *types.RoundMessage) { m.KeyId = two.KeyId })),
		"foreign epoch":           vote(t, a, secondKey),
		"unknown round":           vote(t, a, types.Share{Epoch: 1, Round: 3, Signature: good.Signature}),
		"unknown epoch":           vote(t, a, types.Share{Epoch: 9, Round: 1, Signature: good.Signature}),
		"another holder's share":  vote(t, b, good),
		"not in the committee":    vote(t, stranger, good),
		"not a point":             vote(t, a, types.Share{Epoch: 1, Round: 1, Signature: make([]byte, 48)}),
		"the identity":            vote(t, a, types.Share{Epoch: 1, Round: 1, Signature: append([]byte{0xc0}, make([]byte, 47)...)}),
		"short":                   vote(t, a, types.Share{Epoch: 1, Round: 1, Signature: good.Signature[1:]}),
		"the same round twice":    vote(t, a, good, good),
		"rounds in wrong order":   vote(t, a, types.Share{Epoch: 1, Round: 2, Signature: good.Signature}, good),
		"too many":                vote(t, a, good, types.Share{Epoch: 2, Round: 1, Signature: good.Signature}, types.Share{Epoch: 2, Round: 2, Signature: good.Signature}, types.Share{Epoch: 2, Round: 3, Signature: good.Signature}, types.Share{Epoch: 2, Round: 4, Signature: good.Signature}),
		"not protobuf":            {Validator: a.address(), Data: []byte{0xff}},
		"not canonical":           {Validator: a.address(), Data: append(slices.Clone(early.Data), 0x10, 0x01)},
		"longer than the maximum": {Validator: a.address(), Data: make([]byte, types.MaxSlotBytes+1)},
	} {
		f.apply(v)
		require.Empty(t, f.received(1, 1), name)
		require.Empty(t, f.received(1, 2), name)
	}

	// The same share counts once, in one block and across blocks.
	f.apply(early, early)
	f.at(8).apply(early)
	require.Equal(t, []uint32{0}, f.received(1, 1))
	f.apply(vote(t, b, signed(t, b, 1, 1, right)), early)
	require.Equal(t, []uint32{0, 1}, f.received(1, 1))
	f = f.at(12)
	f.apply(vote(t, c, signed(t, c, 1, 1, right)))
	require.Equal(t, []uint32{0, 1, 2}, f.received(1, 1))
	require.Len(t, f.ctx.EventManager().Events(), 1)
	require.Equal(t, "RoundReady", f.ctx.EventManager().Events()[0].Type)
	require.Empty(t, f.received(1, 2))
}

// A validator signs the oldest rounds it has not signed, at most four, and
// nobody can use up the checks of the others.
func TestBacklogAndWork(t *testing.T) {
	const n = 64
	powers := slices.Repeat([]int64{1}, n)
	validators := newValidators(powers...)
	g := *types.DefaultGenesis()
	g.Epochs = []types.Epoch{give(t, "large", types.Epoch{Number: 1, ActivationHeight: 1, RoundInterval: 1}, 33, validators, map[*validator][]beacon.KeyFile{})}
	f := newFixture(t, g, 1)
	for h := int64(1); h <= 6; h++ {
		f.at(h).request(fmt.Sprint("d", h))
	}
	extend := func(v *validator, height int64) []types.Share {
		f.k.SetSigner(v.keys)
		data, err := f.k.Slot().Extend(f.at(height).ctx)
		require.NoError(t, err)
		require.LessOrEqual(t, len(data), types.MaxSlotBytes)
		shares, err := types.DecodeSlot(data)
		require.NoError(t, err)
		return shares
	}
	numbers := func(shares []types.Share) (out []uint64) {
		for _, s := range shares {
			out = append(out, s.Round)
		}
		return out
	}
	require.Empty(t, extend(validators[0], 2), "2 is the first cutoff")
	require.Equal(t, []uint64{1}, numbers(extend(validators[0], 3)))
	require.Equal(t, []uint64{1, 2, 3, 4}, numbers(extend(validators[0], 20)))

	// Thirty-one holders come first with four bad shares each. The others'
	// first shares still count, and they are just enough.
	f = f.at(21)
	var votes []voteexttypes.Vote
	for i, v := range validators {
		shares := extend(v, 20)
		if i < 31 {
			for j := range shares {
				shares[j].Signature = make([]byte, 48)
			}
		}
		votes = append(votes, vote(t, v, shares...))
	}
	f.apply(votes...)
	require.Len(t, f.received(1, 1), 33)
	require.Empty(t, f.received(1, 2))
	require.Equal(t, []uint64{2, 3, 4, 5}, numbers(extend(validators[40], 21)))
	require.Nil(t, func() []types.Share {
		f.k.SetSigner(nil)
		b, _ := f.k.Slot().Extend(f.ctx)
		s, _ := types.DecodeSlot(b)
		return s
	}())
}

func TestRefusals(t *testing.T) {
	validators, files := newValidators(1, 1, 1, 1), map[*validator][]beacon.KeyFile{}
	one := give(t, "one", types.Epoch{Number: 1, ActivationHeight: 5, RoundInterval: 3}, 3, validators, files)
	two := give(t, "two", types.Epoch{Number: 2, ActivationHeight: 11, RoundInterval: 3}, 3, validators, files)
	f := newFixture(t, *types.DefaultGenesis(), 1).at(3)
	server := keeper.NewMsgServerImpl(f.k)
	register := func(f fixture, signer string, e types.Epoch) error {
		_, err := server.RegisterEpoch(f.ctx, &types.MsgRegisterEpoch{Authority: signer, Epoch: e})
		return err
	}
	edit := func(e types.Epoch, change func(*types.Epoch)) types.Epoch { change(&e); return e }

	_, _, err := f.k.CommitAudit(f.ctx, audit(month, batch(5)))
	require.ErrorContains(t, err, "no randomness epoch is active")
	require.ErrorIs(t, register(f, owner, one), pledgeway.ErrUnauthorized)
	require.ErrorContains(t, register(f, authority, two), "the first epoch is 1")
	require.ErrorContains(t, register(f.at(5), authority, one), "above the current height")
	// What the caller says about assigned fields is ignored.
	require.NoError(t, register(f, authority, edit(one, func(e *types.Epoch) { e.KeyId, e.RegisteredHeight = nil, 99 })))
	require.NoError(t, register(f.at(4), authority, one), "the same again")
	stored, err := f.k.Epochs.Get(f.ctx, 1)
	require.NoError(t, err)
	require.EqualValues(t, 3, stored.RegisteredHeight)
	require.Equal(t, one.KeyId, stored.KeyId)
	require.ErrorIs(t, register(f, authority, edit(one, func(e *types.Epoch) { e.RoundInterval = 4 })), pledgeway.ErrConflict)
	require.ErrorContains(t, register(f, authority, edit(two, func(e *types.Epoch) { e.ActivationHeight = 12 })), "cutoff of epoch 1")
	require.ErrorContains(t, register(f, authority, give(t, "one", types.Epoch{Number: 2, ActivationHeight: 11, RoundInterval: 3}, 3, validators, map[*validator][]beacon.KeyFile{})), "new key")
	_, _, err = f.at(4).k.CommitAudit(f.at(4).ctx, audit(month, batch(5)))
	require.ErrorContains(t, err, "no randomness epoch is active")
	require.NoError(t, register(f, authority, two))

	f = f.at(6)
	for name, c := range map[string]struct {
		change func(m *types.MsgCommitAudit)
		text   string
	}{
		"other signer":    {func(m *types.MsgCommitAudit) { m.Requester = funder }, "only the owner"},
		"other namespace": {func(m *types.MsgCommitAudit) { m.Namespace = "nobody" }, "not found"},
		"foreign member":  {func(m *types.MsgCommitAudit) { m.Obligations = []string{"other/R1"}; m.SampleSize = 1 }, "not in namespace"},
		"unfunded":        {func(m *types.MsgCommitAudit) { m.Obligations = append(m.Obligations, "demo/open") }, "not funded"},
		"other funder":    {func(m *types.MsgCommitAudit) { m.Obligations = append(m.Obligations, "demo/elses") }, "with funder"},
		"unknown member":  {func(m *types.MsgCommitAudit) { m.Obligations = append(m.Obligations, "demo/none") }, "not found"},
		"unsorted":        {func(m *types.MsgCommitAudit) { slices.Reverse(m.Obligations) }, "out of order"},
		"repeated":        {func(m *types.MsgCommitAudit) { m.Obligations[1] = m.Obligations[0] }, "repeated"},
		"empty":           {func(m *types.MsgCommitAudit) { m.Obligations = nil }, "a population has"},
		"too many":        {func(m *types.MsgCommitAudit) { m.Obligations = batch(1001) }, "a population has"},
		"no sample":       {func(m *types.MsgCommitAudit) { m.SampleSize = 0 }, "sample size"},
		"sample too big":  {func(m *types.MsgCommitAudit) { m.SampleSize = 101 }, "sample size"},
		"month":           {func(m *types.MsgCommitAudit) { m.Period = "2026-13" }, "must be a month"},
		"spelling":        {func(m *types.MsgCommitAudit) { m.Period = "2026-1" }, "must be a month"},
		"future":          {func(m *types.MsgCommitAudit) { m.Period = "2027-01" }, "has not ended"},
		"funder":          {func(m *types.MsgCommitAudit) { m.Funder = "someone" }, "funder"},
	} {
		m := audit(month, batch(100))
		c.change(m)
		_, _, err := f.k.CommitAudit(f.ctx, m)
		require.ErrorContains(t, err, c.text, name)
	}
	for name, m := range map[string]*types.MsgRequestRandomness{
		"signer":     {Requester: funder, Draw: "demo/x", InputCommitment: make([]byte, 32)},
		"ID":         {Requester: owner, Draw: "demo", InputCommitment: make([]byte, 32)},
		"commitment": {Requester: owner, Draw: "demo/x", InputCommitment: make([]byte, 31)},
		"rule":       {Requester: owner, Draw: "demo/x", InputCommitment: make([]byte, 32), SamplingRule: 2},
		"audit name": {Requester: owner, Draw: "demo/audit.x", InputCommitment: make([]byte, 32)},
	} {
		_, _, err := f.k.Request(f.ctx, m)
		require.Error(t, err, name)
	}
	pages, err := keeper.NewQueryServerImpl(f.k).PendingRounds(f.ctx, &types.QueryPendingRoundsRequest{})
	require.NoError(t, err)
	require.Empty(t, pages.Rounds, "a refused request opens no round")

	_, err = server.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: owner, Params: types.DefaultParams()})
	require.ErrorIs(t, err, pledgeway.ErrUnauthorized)
	_, err = server.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: authority})
	require.Error(t, err)
	epochs, err := keeper.NewQueryServerImpl(f.k).Epochs(f.ctx, &types.QueryEpochsRequest{Pagination: &query.PageRequest{Limit: 1}})
	require.NoError(t, err)
	require.Len(t, epochs.Epochs, 1)
	require.NotNil(t, epochs.Pagination.NextKey)
	_, err = keeper.NewQueryServerImpl(f.k).GetRound(f.ctx, &types.QueryGetRoundRequest{Epoch: 1, Round: 3})
	require.ErrorContains(t, err, "no round 3", "epoch 2 starts at the cutoff of round 2")
}

// Whatever order, loss, repetition and lies a random run brings, every round
// ends with the one signature its key can give, or waits with its true shares.
func TestRandomDelivery(t *testing.T) {
	validators := newValidators(1, 1, 1, 1, 1, 1, 1)
	e := give(t, "random", types.Epoch{Number: 1, ActivationHeight: 1, RoundInterval: 2}, 4, validators, map[*validator][]beacon.KeyFile{})
	g := *types.DefaultGenesis()
	g.Epochs = []types.Epoch{e}
	outputs := map[uint64][]byte{}
	for seed := range int64(8) {
		r := rand.New(rand.NewSource(seed))
		f := newFixture(t, g, 1)
		honest := map[uint64]map[uint32]bool{}
		var replay []voteexttypes.Vote
		for h := int64(2); h < 40; h++ {
			f = f.at(h)
			var votes []voteexttypes.Vote
			for i, v := range validators {
				f.k.SetSigner(v.keys)
				data, err := f.k.Slot().Extend(f.at(h - 1).ctx)
				require.NoError(t, err)
				shares, err := types.DecodeSlot(data)
				require.NoError(t, err)
				switch r.Intn(5) {
				case 0, 1:
					continue
				case 2:
					for j := range shares {
						shares[j].Signature[20+r.Intn(28)] ^= byte(1 + r.Intn(255))
					}
				default:
					for _, s := range shares {
						if honest[s.Round] == nil {
							honest[s.Round] = map[uint32]bool{}
						}
						honest[s.Round][uint32(i)] = true
					}
				}
				votes = append(votes, vote(t, v, shares...))
			}
			votes = append(votes, replay...)
			r.Shuffle(len(votes), func(i, j int) { votes[i], votes[j] = votes[j], votes[i] })
			f.apply(votes...)
			replay = votes[:min(2, len(votes))]
			if h < 30 && r.Intn(2) == 0 {
				f.request(fmt.Sprint("d", h))
			}
		}
		resolved := 0
		require.NoError(t, f.k.Rounds.Walk(f.ctx, nil, func(id collections.Pair[uint64, uint64], round types.Round) (bool, error) {
			for _, index := range f.received(1, round.Number) {
				require.True(t, honest[round.Number][index], "round %d has a share nobody sent", round.Number)
			}
			if round.Status == ready {
				resolved++
				if outputs[round.Number] == nil {
					outputs[round.Number] = round.Signature
				}
				require.Equal(t, outputs[round.Number], round.Signature)
			}
			return false, nil
		}))
		require.Greater(t, resolved, 3)
		exported, err := f.k.ExportGenesis(f.ctx)
		require.NoError(t, err)
		imported := newFixture(t, *exported, 40)
		again, err := imported.k.ExportGenesis(imported.ctx)
		require.NoError(t, err)
		require.Equal(t, exported, again)
	}
}

func TestUnusedModuleExportsItsDefault(t *testing.T) {
	f := newFixture(t, *types.DefaultGenesis(), 1)
	require.NoError(t, f.k.BeginBlocker(f.at(2).ctx))
	g, err := f.k.ExportGenesis(f.ctx)
	require.NoError(t, err)
	require.Equal(t, types.DefaultGenesis(), g)
}

func TestGenesisRefusals(t *testing.T) {
	validators, files := newValidators(1, 1, 1, 1), map[*validator][]beacon.KeyFile{}
	one := give(t, "one", types.Epoch{Number: 1, ActivationHeight: 1, RoundInterval: 3}, 3, validators, files)
	two := give(t, "two", types.Epoch{Number: 2, ActivationHeight: 7, RoundInterval: 3}, 3, validators, files)
	g := *types.DefaultGenesis()
	g.Epochs = []types.Epoch{one, two}
	f := newFixture(t, g, 1).at(2)
	_, _, err := f.k.CommitAudit(f.ctx, audit(month, batch(10)))
	require.NoError(t, err)
	f = f.at(6)
	message := types.RoundMessage{ChainId: chainID, Epoch: 1, KeyId: one.KeyId, Round: 1}
	var votes []voteexttypes.Vote
	for _, v := range validators {
		votes = append(votes, vote(t, v, signed(t, v, 1, 1, message)))
	}
	f.apply(votes...)
	f.at(8).request("later")
	f = f.at(12)
	message = types.RoundMessage{ChainId: chainID, Epoch: 2, KeyId: two.KeyId, Round: 1}
	f.apply(vote(t, validators[0], signed(t, validators[0], 2, 1, message)), vote(t, validators[2], signed(t, validators[2], 2, 1, message)))

	export := func() types.GenesisState {
		g, err := f.k.ExportGenesis(f.ctx)
		require.NoError(t, err)
		b, err := g.Marshal()
		require.NoError(t, err)
		var out types.GenesisState
		require.NoError(t, out.Unmarshal(b))
		return out
	}
	good := export()
	require.Len(t, good.Shares, 2)
	second := newFixture(t, good, 13)
	again, err := second.k.ExportGenesis(second.ctx)
	require.NoError(t, err)
	require.Equal(t, good, *again)
	// The pending round goes on where it was.
	second.at(14).apply(vote(t, validators[3], signed(t, validators[3], 2, 1, message)))
	require.Equal(t, []uint32{0, 2, 3}, second.received(2, 1))

	require.Error(t, good.Verify("Pledgeway-2", 13))
	require.ErrorContains(t, good.Verify(chainID, 5), "the chain cannot start at 5")
	for name, change := range map[string]func(g *types.GenesisState){
		"params":         func(g *types.GenesisState) { g.Params.MaxPageSize = 0 },
		"epoch missing":  func(g *types.GenesisState) { g.Epochs = g.Epochs[1:] },
		"epoch order":    func(g *types.GenesisState) { slices.Reverse(g.Epochs) },
		"epoch boundary": func(g *types.GenesisState) { g.Epochs[1].ActivationHeight = 8 },
		"key ID":         func(g *types.GenesisState) { g.Epochs[0].KeyId[0] ^= 1 },
		"public share": func(g *types.GenesisState) {
			g.Epochs[0].Participants[0].PublicShare = g.Epochs[0].Participants[1].PublicShare
		},
		"registered late":    func(g *types.GenesisState) { g.Epochs[0].RegisteredHeight = 1 },
		"round cutoff":       func(g *types.GenesisState) { g.Rounds[0].CutoffHeight++ },
		"round twice":        func(g *types.GenesisState) { g.Rounds = append(g.Rounds, g.Rounds[1]) },
		"round without draw": func(g *types.GenesisState) { g.Draws, g.Audits = g.Draws[1:], nil },
		"signature": func(g *types.GenesisState) {
			g.Rounds[0].Signature = good.Shares[0].Signature
			g.Rounds[0].Output = beacon.Output(good.Shares[0].Signature)
		},
		"output":              func(g *types.GenesisState) { g.Rounds[0].Output[0] ^= 1 },
		"contributors":        func(g *types.GenesisState) { g.Rounds[0].Contributors[2] = 9 },
		"ready again pending": func(g *types.GenesisState) { g.Rounds[0].Status = pending },
		"pending now ready":   func(g *types.GenesisState) { g.Rounds[1].Status = ready },
		"unavailable":         func(g *types.GenesisState) { g.Rounds[1].Status = unavailable },
		"share for nothing":   func(g *types.GenesisState) { g.Shares[0].Epoch, g.Shares[0].Round = 1, 1 },
		"share twice":         func(g *types.GenesisState) { g.Shares[1].Index = 0 },
		"share by nobody":     func(g *types.GenesisState) { g.Shares[1].Index = 9 },
		"share of another":    func(g *types.GenesisState) { g.Shares[1].Index = 3 },
		"enough shares":       func(g *types.GenesisState) { s := g.Shares[1]; s.Index = 3; g.Shares = append(g.Shares, s) },
		"draw height":         func(g *types.GenesisState) { g.Draws[0].Height = 4 },
		"draw round":          func(g *types.GenesisState) { g.Draws[1].Request.Round = 2 },
		"draw key":            func(g *types.GenesisState) { g.Draws[1].Request.KeyId = one.KeyId },
		"draw chain":          func(g *types.GenesisState) { g.Draws[1].Request.ChainId = "x" },
		"draw input":          func(g *types.GenesisState) { g.Draws[0].Request.InputCommitment[0] ^= 1 },
		"draw digest":         func(g *types.GenesisState) { g.Draws[0].Digest = nil },
		"month":               func(g *types.GenesisState) { g.Months[0].Period = "2026-13" },
		"month in the future": func(g *types.GenesisState) { g.Months[0].FirstHeight = 14 },
		"months overlap": func(g *types.GenesisState) {
			g.Months = append(g.Months, types.Month{Period: "2027-01", FirstHeight: 1})
		},
		"months out of order": func(g *types.GenesisState) {
			g.Months = append(g.Months, types.Month{Period: "2026-11", FirstHeight: 3})
		},
		"population":    func(g *types.GenesisState) { g.Audits[0].Population.Members[0] = "demo/R000" },
		"no population": func(g *types.GenesisState) { g.Audits = nil },
	} {
		g := export()
		change(&g)
		require.Error(t, g.Verify(chainID, 13), name)
	}
}
