package pledgeway_test

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	wasmkeeper "github.com/CosmWasm/wasmd/x/wasm/keeper"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/stretchr/testify/require"

	fees "github.com/terra-money/core/v2/x/fees/types"
	listtypes "github.com/terra-money/core/v2/x/listoracle/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	policy "github.com/terra-money/core/v2/x/policy/types"
	ticker "github.com/terra-money/core/v2/x/ticker/types"
	topics "github.com/terra-money/core/v2/x/topics/types"
	voteext "github.com/terra-money/core/v2/x/voteext/types"
)

// eSay has validators with this much of 70 power sign one report about the
// wallets of this chain, and applies it.
func eSay(c *Chain, power int, r listtypes.SourceReport) {
	r.Source, r.Version, r.Evidence = eList, 1, make([]byte, 32)
	slices.SortFunc(r.Changes, func(a, b listtypes.Change) int { return listtypes.CompareChanges(a, b) })
	data, err := (&listtypes.WalletSlot{Reports: []listtypes.SourceReport{r}}).Marshal()
	require.NoError(c.t, err)
	votes := voteext.Votes{Height: c.Height() - 1, SignedTime: c.Unix(), TotalPower: 70}
	for i := range power / 10 {
		votes.Votes = append(votes.Votes, voteext.Vote{Validator: []byte{byte(i)}, Power: 10, Data: data})
	}
	require.NoError(c.t, c.App.Keepers.ListOracleKeeper.Slot().Apply(c.Ctx, votes))
}

func eChange(c *Chain, who string, add bool) listtypes.Change {
	x := listtypes.Change{Network: eLocal, Address: c.Actor(who).Acc(), Record: "r-" + who, Operation: listtypes.Operation_OPERATION_REMOVE}
	if add {
		x.Category, x.Operation = "sanctioned", listtypes.Operation_OPERATION_ADD
	}
	return x
}

// The funder's vault pays nobody who is on the list, and pays the others.
func TestEListedSupplierIsNotPaid(t *testing.T) {
	c := New(t)
	r := NewR1(c)
	params := listtypes.DefaultParams()
	params.LocalNetwork = eLocal
	source := eSource()
	source.Simulated = false
	c.OK(&listtypes.MsgUpdateParams{Authority: c.Gov(), Params: params}, &listtypes.MsgSetSource{Authority: c.Gov(), Source: source})
	rules := r.VaultRules()
	rules.RequiredFeeds = []string{eList}
	c.OK(&policy.MsgSetRules{Signer: c.Actor("funder").String(), Rules: rules})
	r.SubmitFunding("fund-R1")
	r.Enqueue("pay-R1", "fill-R1")
	c.NextBlock(1)
	pay := func(r *R1) topics.CommandState {
		out, err := r.Tx(r.ExecuteMsg("worker", "pay-R1"))
		if err != nil {
			r.t.Log("refused:", err)
			return 0
		}
		require.Len(r.t, out, 1)
		cmd := r.Command("pay-R1")
		r.t.Log(cmd.State, cmd.Reason, cmd.LastAttempt)
		return cmd.State
	}
	index := func(c *Chain) uint64 {
		g, err := c.App.Keepers.ListOracleKeeper.ExportGenesis(c.Ctx)
		require.NoError(c.t, err)
		for _, i := range g.Indexes {
			if i.Source == eList {
				return i.Index
			}
		}
		return 0
	}
	confirm := func(c *Chain, power int, publication uint64) {
		eSay(c, power, listtypes.SourceReport{Publication: publication, Complete: true, ConfirmedIndex: index(c)})
	}
	for _, tc := range []struct {
		name string
		do   func(c *Chain)
		paid bool
	}{
		{"nobody confirmed the list", func(c *Chain) {}, false},
		{"four of seven confirmed it", func(c *Chain) { confirm(c, 40, 1) }, false},
		{"five of seven confirmed it", func(c *Chain) { confirm(c, 50, 1) }, true},
		{"five of seven listed the supplier", func(c *Chain) {
			eSay(c, 50, listtypes.SourceReport{Publication: 1, Changes: []listtypes.Change{eChange(c, "supplier", true)}})
			c.NextBlock(1)
			confirm(c, 50, 1)
		}, false},
		{"four of seven listed the supplier", func(c *Chain) {
			eSay(c, 40, listtypes.SourceReport{Publication: 1, Changes: []listtypes.Change{eChange(c, "supplier", true)}})
			confirm(c, 50, 1)
		}, true},
		{"somebody else is listed", func(c *Chain) {
			eSay(c, 50, listtypes.SourceReport{Publication: 1, Changes: []listtypes.Change{eChange(c, "supplier2", true)}})
			c.NextBlock(1)
			confirm(c, 50, 1)
		}, true},
		{"the supplier was taken off", func(c *Chain) {
			eSay(c, 50, listtypes.SourceReport{Publication: 1, Changes: []listtypes.Change{eChange(c, "supplier", true)}})
			c.NextBlock(1)
			eSay(c, 50, listtypes.SourceReport{Publication: 2, Changes: []listtypes.Change{eChange(c, "supplier", false)}})
			c.NextBlock(1)
			confirm(c, 50, 2)
		}, true},
		{"an old publication takes the supplier off", func(c *Chain) {
			eSay(c, 50, listtypes.SourceReport{Publication: 2, Changes: []listtypes.Change{eChange(c, "supplier", true)}})
			c.NextBlock(1)
			confirm(c, 50, 2)
			eSay(c, 50, listtypes.SourceReport{Publication: 1, Changes: []listtypes.Change{eChange(c, "supplier", false)}})
		}, false},
		{"the confirmation is too old", func(c *Chain) { confirm(c, 50, 1); c.NextBlock(40) }, false},
		// Publication 2 lists the supplier and the resolver. The validators
		// have applied its first part only, and no one says it is complete.
		{"half of the publication that lists the supplier", func(c *Chain) {
			confirm(c, 50, 1)
			c.NextBlock(1)
			eSay(c, 50, listtypes.SourceReport{Publication: 2, Changes: []listtypes.Change{eChange(c, "resolver", true)}})
		}, false},
		{"the last confirmation was before a halt of three days", func(c *Chain) { confirm(c, 50, 1); c.SkipTime(72 * time.Hour) }, false},
	} {
		r.ForkR1(t, tc.name, func(t *testing.T, r *R1) {
			tc.do(r.Chain)
			state := pay(r)
			if tc.paid {
				require.Equal(t, topics.CommandState_COMMAND_STATE_SUCCEEDED, state)
				r.RequirePaidOnce()
				return
			}
			require.Zero(t, r.Balance(r.Actor("supplier"), Denom), "the supplier was paid")
		})
	}
	// Whoever proposes the block that hides the votes also chooses its
	// transactions. An attempt in it must not cost the payment anything.
	r.ForkR1(t, "an attempt while votes were hidden", func(t *testing.T, r *R1) {
		confirm(r.Chain, 50, 1)
		require.NoError(t, r.App.Keepers.ListOracleKeeper.Slot().Apply(r.Ctx, voteext.Votes{Height: r.Height() - 1, TotalPower: 70, Unseen: 70}))
		for range 3 {
			require.Equal(t, topics.CommandState_COMMAND_STATE_PENDING, pay(r))
		}
		require.Zero(t, r.Balance(r.Actor("supplier"), Denom))
		r.NextBlock(1)
		require.Equal(t, topics.CommandState_COMMAND_STATE_SUCCEEDED, pay(r))
		r.RequirePaidOnce()
	})
}

// eTickContract is a contract whose sudo entry point stores its environment
// and answers with response. It is the "error" contract of the application's
// own ticker test with another data section.
func eTickContract(t *testing.T, response string) []byte {
	const base = "AGFzbQEAAAABHwZgAn9/AGAAAGABfwF/YAF/AGADf39/AX9gAn9/AX8CEAEDZW52CGRiX3dyaXRlAAADBgUBAgMEBQUDAQACBgcBfwFBgCALB00GBm1lbW9yeQIAE2ludGVyZmFjZV92ZXJzaW9uXzgAAQhhbGxvY2F0ZQACCmRlYWxsb2NhdGUAAwtpbnN0YW50aWF0ZQAEBHN1ZG8ABQpHBQIACy8BAX8jACEBIAEgAUEMajYCACABIAA2AgQgAUEANgIIIAEgAGpBE2pBeHEkACABCwIACwQAQRALCgBBMCAAEABBIAsLkwEGAEEQCwwAAQAAPgAAAD4AAAAAQSALDIABAAAOAAAADgAAAABBMAsMAAIAAAEAAAABAAAAAEGAAgs+eyJvayI6eyJtZXNzYWdlcyI6W10sImF0dHJpYnV0ZXMiOltdLCJldmVudHMiOltdLCJkYXRhIjpudWxsfX0AQYADCw57ImVycm9yIjoibm8ifQBBgAQLAW4ANwRuYW1lAQgBAAV3cml0ZQIdAgICAARzaXplAQZyZWdpb24FAgADZW52AQNtc2cHBwEABG5leHQ="
	code, err := base64.StdEncoding.DecodeString(base)
	require.NoError(t, err)
	out, rest := code[:8:8], code[8:]
	for len(rest) > 0 {
		size, n := binary.Uvarint(rest[1:])
		end := 1 + n + int(size)
		if rest[0] < 11 {
			out = append(out, rest[:end]...)
		}
		rest = rest[end:]
	}
	const at = 65536
	region := func(offset, length int) []byte {
		b := binary.LittleEndian.AppendUint32(nil, uint32(offset))
		b = binary.LittleEndian.AppendUint32(b, uint32(length))
		return binary.LittleEndian.AppendUint32(b, uint32(length))
	}
	ok := `{"ok":{"messages":[],"attributes":[],"events":[],"data":null}}`
	data := []byte{6}
	for _, s := range []struct {
		offset int
		bytes  []byte
	}{{16, region(1024, len(ok))}, {1024, []byte(ok)}, {32, region(at, len(response))}, {48, region(512, 1)}, {512, []byte("n")}, {at, []byte(response)}} {
		data = append(data, 0, 0x41)
		v := s.offset
		for ; v >= 64; v >>= 7 {
			data = append(data, byte(v&0x7f)|0x80)
		}
		data = append(data, byte(v), 0x0b)
		data = binary.AppendUvarint(data, uint64(len(s.bytes)))
		data = append(data, s.bytes...)
	}
	out = binary.AppendUvarint(append(out, 11), uint64(len(data)))
	return append(out, data...)
}

func eInstall(c *Chain, code []byte) sdk.AccAddress {
	k := wasmkeeper.NewGovPermissionKeeper(c.App.Keepers.WasmKeeper.Keeper)
	id, _, err := k.Create(c.Ctx, c.Actor("funder").Acc(), code, nil)
	require.NoError(c.t, err)
	contract, _, err := k.Instantiate(c.Ctx, id, c.Actor("funder").Acc(), nil, []byte("{}"), "test", nil)
	require.NoError(c.t, err)
	return contract
}

// eRestart ends the block, exports it and starts a new application, which runs
// the next block at once. NextBlock then ends that block a second time.
func eRestart(c *Chain) {
	_, err := c.App.EndBlocker(c.Ctx)
	require.NoError(c.t, err)
	c.importInto(c.Export())
}

func eLastTick(c *Chain, contract sdk.AccAddress) int64 {
	var env struct{ Block struct{ Height int64 } }
	if raw := c.App.Keepers.WasmKeeper.QueryRaw(c.Ctx, contract, []byte("n")); raw != nil {
		require.NoError(c.t, json.Unmarshal(raw, &env))
	}
	return env.Block.Height
}

func eTargets(c *Chain) []ticker.Target {
	g, err := c.App.Keepers.TickerKeeper.ExportGenesis(c.Ctx)
	require.NoError(c.t, err)
	return g.Targets
}

// Contracts that attack through what they answer. The honest one, which is
// last in every block, must be called at every height with the same state.
func TestEHostileTickContracts(t *testing.T) {
	c := New(t)
	message := func(m string) string {
		return `{"ok":{"messages":[{"id":1,"msg":` + m + `,"gas_limit":null,"reply_on":"never"}],"attributes":[],"events":[],"data":null}}`
	}
	coins := func(amount string) string { return `[{"denom":"` + Denom + `","amount":"` + amount + `"}]` }
	send := func(to, amount string) string {
		return `{"bank":{"send":{"to_address":"` + to + `","amount":` + coins(amount) + `}}}`
	}
	remove, err := (&ticker.MsgRemoveTarget{Authority: c.Gov(), Id: 1}).Marshal()
	require.NoError(t, err)
	attributes := strings.TrimSuffix(strings.Repeat(`{"key":"k","value":"`+strings.Repeat("v", 480)+`"},`, 120), ",")
	hostile := []struct{ name, response string }{
		{"sends what it does not have", message(send(c.Actor("mallory").String(), "5"))},
		{"sends a negative amount", message(send(c.Actor("mallory").String(), "-5"))},
		{"sends an amount over 256 bits", message(send(c.Actor("mallory").String(), strings.Repeat("9", 90)))},
		{"sends to nowhere", message(send("", "5"))},
		{"removes a target as governance", message(`{"stargate":{"type_url":"/pledge.ticker.v1.MsgRemoveTarget","value":"` + base64.StdEncoding.EncodeToString(remove) + `"}}`)},
		{"calls itself", message(`{"wasm":{"execute":{"contract_addr":"` + c.Actor("mallory").String() + `","msg":"e30=","funds":[]}}}`)},
		{"answers with junk", strings.Repeat("{", 40_000)},
		{"answers with nothing", ``},
		{"a great many attributes", `{"ok":{"messages":[],"attributes":[` + attributes + `],"events":[],"data":null}}`},
		{"a very long error", `{"error":"` + strings.Repeat("e", 60_000) + `"}`},
		{"sends its own money", message(send(c.Actor("resolver").String(), "5"))},
	}
	c.OK(&ticker.MsgUpdateParams{Authority: c.Gov(), Params: ticker.Params{MaxTargets: 32, MaxBlockGas: 100_000_000, OverheadGas: 100_000}})
	var contracts []sdk.AccAddress
	for _, h := range hostile {
		contracts = append(contracts, eInstall(c, eTickContract(t, h.response)))
	}
	contracts = append(contracts, eInstall(c, eTickContract(t, `{"ok":{"messages":[],"attributes":[],"events":[],"data":null}}`)))
	rich := len(hostile) - 1
	require.NoError(t, c.App.Keepers.BankKeeper.SendCoins(c.Ctx, c.Actor("mallory").Acc(), contracts[rich], sdk.NewCoins(sdk.NewInt64Coin(Denom, 12))))
	for _, a := range contracts {
		c.OK(&ticker.MsgRegisterTarget{Authority: c.Gov(), Contract: a.String(), IntervalBlocks: 1, GasLimit: 2_000_000, FailureThreshold: 3, Enabled: true})
	}
	honest := contracts[len(contracts)-1]
	mallory := c.Balance(c.Actor("mallory"), Denom)
	c.NextBlock(1)
	for i := range 4 {
		began := time.Now()
		c.NextBlock(1)
		require.Less(t, time.Since(began), 5*time.Second)
		require.Equal(t, c.Height()-1, eLastTick(c, honest), "the last target was not called at its height")
		if i == 1 {
			eRestart(c)
			require.Equal(t, c.Height(), eLastTick(c, honest))
		}
	}
	require.Equal(t, mallory, c.Balance(c.Actor("mallory"), Denom))
	targets := eTargets(c)
	require.Len(t, targets, len(contracts))
	for i, h := range hostile {
		got := targets[i]
		t.Logf("%-34s %s, %d ok, %d failed, %d gas", h.name, got.LastResult, got.Successes, got.Failures, got.LastGasUsed)
		if i == rich {
			require.EqualValues(t, 2, got.Successes, "it paid twice and then had nothing left")
			require.EqualValues(t, 10, c.Balance(c.Actor("resolver"), Denom))
			continue
		}
		if got.Failures > 0 {
			require.Zero(t, eLastTick(c, contracts[i]), "a failed tick left a write")
			require.True(t, got.Suspended && !got.Enabled)
		}
		require.LessOrEqual(t, got.LastGasUsed, uint64(2_000_000))
	}
	require.False(t, targets[len(targets)-1].Suspended)
}

// Limits at which real contracts can run: 70 and 70 do not fit into
// 100, 45 and 45 with an overhead of 5 each do, and 99 is then too small.
func TestETickCapacityAndCollidingIntervals(t *testing.T) {
	const unit = 100_000
	c := New(t)
	ok := func(end string) sdk.AccAddress { return eInstall(c, eTickContract(t, end)) }
	good, bad := ok(`{"ok":{"messages":[],"attributes":[],"events":[],"data":null}}`), ok(`{"error":"no"}`)
	register := func(c *Chain, a sdk.AccAddress, interval, gas uint64) error {
		_, err := c.Tx(&ticker.MsgRegisterTarget{Authority: c.Gov(), Contract: a.String(), IntervalBlocks: interval, GasLimit: gas * unit, FailureThreshold: 100, Enabled: true})
		return err
	}
	set := func(c *Chain, limit uint64) error {
		_, err := c.Tx(&ticker.MsgUpdateParams{Authority: c.Gov(), Params: ticker.Params{MaxTargets: 4, MaxBlockGas: limit * unit, OverheadGas: 5 * unit}})
		return err
	}
	require.NoError(t, set(c, 100))
	c.Fork(t, "70 and 70", func(t *testing.T, c *Chain) {
		require.NoError(t, register(c, bad, 2, 70))
		require.Error(t, register(c, good, 3, 70))
	})
	require.NoError(t, register(c, bad, 2, 45))
	require.NoError(t, register(c, good, 3, 45))
	require.Error(t, set(c, 99))
	start, both := eTargets(c), 0
	for range 14 {
		h := c.Height()
		if h%5 == 0 {
			eRestart(c)
			h = c.Height()
		} else {
			c.NextBlock(1)
		}
		ticked := 0
		for i, target := range eTargets(c) {
			interval := []int64{2, 3}[i]
			next := start[i].AnchorHeight
			for next <= h {
				next += interval
			}
			require.Equal(t, next, target.NextHeight, "target %d after %d", i, h)
			require.EqualValues(t, (next-start[i].AnchorHeight)/interval, target.Successes+target.Failures, "target %d missed a height or was called twice by %d", i, h)
			if target.LastHeight == h {
				ticked++
			}
		}
		if ticked == 2 {
			both++
		}
	}
	require.NotZero(t, both)
	require.EqualValues(t, 0, eTargets(c)[0].Successes)
	require.EqualValues(t, 0, eTargets(c)[1].Failures)
}

func eSchedule(c *Chain, predecessor uint64, bps uint32) uint64 {
	// A module has to collect fees before it can have a price.
	c.App.Keepers.FeesKeeper.For("routes")
	res, err := fees.NewQueryClient(c.QueryHelper).Params(c.Ctx, &fees.QueryParamsRequest{})
	require.NoError(c.t, err)
	s := fees.Schedule{Predecessor: predecessor, EffectiveHeight: c.Height() + int64(res.Params.NoticeBlocks), Reference: "proposal/1"}
	if bps > 0 {
		s.Rules = []fees.Rule{{Module: "routes", Action: "completion", Formula: fees.Formula_FORMULA_SHARE, RateBps: bps, Denoms: []string{Denom}}}
	}
	out := Must[fees.MsgSetScheduleResponse](c, &fees.MsgSetSchedule{Authority: c.Gov(), Schedule: s})
	// Nothing in this test depends on the blocks of the notice.
	c.setCtx(c.Ctx.WithBlockHeight(s.EffectiveHeight))
	return out.Revision
}

// Operations of random sizes, in random parts, some reserved first, with
// replays, changed replays, failing pools and restarts between them. The
// community pool gets one unit in a thousand of each operation, rounded down
// once, and the payers lose exactly that.
func TestEFeesAddUp(t *testing.T) {
	c := New(t)
	revision := eSchedule(c, 0, 10)
	pool := func() int64 {
		p, err := c.App.Keepers.DistrKeeper.FeePool.Get(c.Ctx)
		require.NoError(t, err)
		return p.CommunityPool.AmountOf(Denom).TruncateInt64()
	}
	payer := c.Actor("mallory")
	r := rand.New(rand.NewSource(7))
	type operation struct {
		id       string
		terms    *fees.Terms
		total    int64
		fills    int
		paid     int64
		reserved int64
		ended    bool
	}
	var all []*operation
	coin := func(n int64) sdk.Coin { return sdk.NewInt64Coin(Denom, n) }
	charge := func(o *operation, fill string, basis int64) fees.Charge {
		return fees.Charge{Action: "completion", Operation: o.id, Fill: fill, Payer: payer.String(), Basis: coin(basis), Protected: sdkmath.ZeroInt(), Terms: o.terms}
	}
	before, held := c.Balance(payer, Denom), authtypes.NewModuleAddress(fees.ModuleName)
	counts := map[string]int{}
	for step := range 600 {
		f := c.App.Keepers.FeesKeeper.For("routes")
		if step%200 == 150 {
			c.Restart()
			f = c.App.Keepers.FeesKeeper.For("routes")
		}
		if len(all) == 0 || r.Intn(4) == 0 {
			o := &operation{id: fmt.Sprint("op", len(all)), terms: &fees.Terms{Revision: revision, Action: "completion", MaxFee: coin(50), MaxTotal: sdkmath.ZeroInt(), Expires: pledgeway.Deadline{Height: c.Height() + 10_000}}}
			if r.Intn(3) == 0 {
				o.reserved = 1 + r.Int63n(20_000)
				_, _, err := f.Reserve(c.Ctx, charge(o, "", o.reserved))
				require.NoError(t, err)
				counts["reserved"]++
			}
			all = append(all, o)
			continue
		}
		o := all[r.Intn(len(all))]
		if o.reserved > 0 {
			switch r.Intn(4) {
			case 0:
				// A charge beside the reservation would be a second fee.
				if !o.ended {
					_, _, err := f.Collect(c.Ctx, charge(o, "extra", 5_000))
					require.Error(t, err)
				}
			case 1:
				basis := r.Int63n(o.reserved + 1)
				receipt, replayed, err := f.Settle(c.Ctx, o.id, coin(basis))
				if o.ended {
					require.True(t, err != nil || replayed)
					break
				}
				require.NoError(t, err)
				require.Equal(t, basis/1000, receipt.Fee.Amount.Int64())
				o.ended, o.total, o.paid = true, basis, basis/1000
				counts["settled"]++
			case 2:
				_, replayed, err := f.Release(c.Ctx, o.id)
				if o.ended {
					require.True(t, err != nil || replayed)
					break
				}
				require.NoError(t, err)
				o.ended = true
				counts["released"]++
			case 3:
				again, replayed, err := f.Reserve(c.Ctx, charge(o, "", o.reserved))
				require.True(t, err != nil || replayed, "%+v", again)
			}
			continue
		}
		if o.fills > 0 && r.Intn(3) == 0 {
			// The first fill again, unchanged or with another amount.
			basis, err := int64(0), error(nil)
			receipts, err := fees.NewQueryClient(c.QueryHelper).Receipt(c.Ctx, &fees.QueryReceiptRequest{Module: "routes", Operation: o.id, Fill: "0"})
			require.NoError(t, err)
			basis = receipts.Receipt.Basis.Amount.Int64()
			_, replayed, err := f.Collect(c.Ctx, charge(o, "0", basis))
			require.NoError(t, err)
			require.True(t, replayed)
			_, _, err = f.Collect(c.Ctx, charge(o, "0", basis+1_000))
			require.Error(t, err)
			counts["replayed"]++
			continue
		}
		basis := []int64{1, 999, 1_000, 1_001, r.Int63n(9_000) + 1}[r.Intn(5)]
		if r.Intn(5) == 0 {
			restore := c.FailTransfers(authtypes.NewModuleAddress("distribution"))
			due := (o.total+basis)/1000 - o.paid
			_, _, err := f.Collect(c.Ctx, charge(o, fmt.Sprint(o.fills), basis))
			restore()
			if due > 0 {
				require.Error(t, err)
				counts["failed"]++
				continue
			}
			if err != nil {
				continue
			}
		} else if _, _, err := f.Collect(c.Ctx, charge(o, fmt.Sprint(o.fills), basis)); err != nil {
			require.Greater(t, (o.total+basis)/1000, int64(50), "%v", err)
			counts["over the signed fee"]++
			continue
		}
		o.total, o.paid, o.fills = o.total+basis, (o.total+basis)/1000, o.fills+1
		counts["filled"]++
	}
	paid, open := int64(0), int64(0)
	for _, o := range all {
		paid += o.paid
		require.Equal(t, o.total/1000, o.paid)
		if o.reserved > 0 && !o.ended {
			open += o.reserved / 1000
		}
	}
	t.Log(counts, "paid", paid, "held", open)
	require.Equal(t, paid, pool())
	require.Equal(t, open, c.Balance(held, Denom))
	require.Equal(t, before-paid-open, c.Balance(payer, Denom))
}

// A change of the price between two parts of one operation neither charges the
// first part again nor lets the second go free, and a price that begins after
// an operation was done for free does not reach back.
func TestEFeeChangeInTheMiddle(t *testing.T) {
	c := New(t)
	f := func() interface {
		Collect(sdk.Context, fees.Charge) (fees.Receipt, bool, error)
	} {
		return c.App.Keepers.FeesKeeper.For("routes")
	}
	payer := c.Actor("mallory")
	charge := func(id, fill string, basis int64, terms *fees.Terms) fees.Charge {
		return fees.Charge{Action: "completion", Operation: id, Fill: fill, Payer: payer.String(), Basis: sdk.NewInt64Coin(Denom, basis), Terms: terms}
	}
	terms := func(revision uint64) *fees.Terms {
		return &fees.Terms{Revision: revision, Action: "completion", MaxFee: sdk.NewInt64Coin(Denom, 100), Expires: pledgeway.Deadline{Height: c.Height() + 1_000_000}}
	}
	start := c.Balance(payer, Denom)
	free := charge("free", "0", 50_000, nil)
	_, _, err := f().Collect(c.Ctx, free)
	require.NoError(t, err)
	one := eSchedule(c, 0, 10)
	first := terms(one)
	_, _, err = f().Collect(c.Ctx, charge("a", "0", 10_000, first))
	require.NoError(t, err)
	require.Equal(t, start-10, c.Balance(payer, Denom))
	two := eSchedule(c, one, 20)
	_, _, err = f().Collect(c.Ctx, charge("a", "1", 10_000, first))
	require.Error(t, err, "the payer signed for the old schedule")
	_, _, err = f().Collect(c.Ctx, charge("a", "1", 10_000, terms(two)))
	require.Error(t, err, "one operation under two signatures")
	_, _, err = f().Collect(c.Ctx, charge("a", "1", 10_000, nil))
	require.Error(t, err)
	require.Equal(t, start-10, c.Balance(payer, Denom))
	_, replayed, err := f().Collect(c.Ctx, charge("a", "0", 10_000, first))
	require.NoError(t, err)
	require.True(t, replayed)
	// A free effect leaves no receipt, so this is an error and not a replay.
	_, _, err = f().Collect(c.Ctx, free)
	require.Error(t, err)
	require.Equal(t, start-10, c.Balance(payer, Denom))
}

// The payer signed one maximum for one operation. Once its reservation is
// settled, a fill of the same operation must not take the fee again.
func TestESettledOperationPaysNoMore(t *testing.T) {
	c := New(t)
	revision := eSchedule(c, 0, 10)
	payer := c.Actor("mallory")
	f := c.App.Keepers.FeesKeeper.For("routes")
	charge := fees.Charge{Action: "completion", Operation: "one", Payer: payer.String(), Basis: sdk.NewInt64Coin(Denom, 50_000), Protected: sdkmath.ZeroInt(),
		Terms: &fees.Terms{Revision: revision, Action: "completion", MaxFee: sdk.NewInt64Coin(Denom, 50), Expires: pledgeway.Deadline{Height: c.Height() + 1_000}}}
	start := c.Balance(payer, Denom)
	_, _, err := f.Reserve(c.Ctx, charge)
	require.NoError(t, err)
	_, _, err = f.Settle(c.Ctx, "one", charge.Basis)
	require.NoError(t, err)
	require.EqualValues(t, 50, start-c.Balance(payer, Denom))
	charge.Fill = "late"
	_, _, err = f.Collect(c.Ctx, charge)
	require.EqualValues(t, 50, start-c.Balance(payer, Denom), "the payer signed at most 50 for the operation")
	require.Error(t, err)
}
