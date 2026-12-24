package types_test

import (
	"testing"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/operationalrisk/types"
)

func addr(name string) string {
	b := make([]byte, 20)
	copy(b, name)
	return sdk.AccAddress(b).String()
}

func budget(id, measure string) types.Budget {
	return types.Budget{
		Id: id, Measure: measure, Capacity: sdkmath.NewInt(100), MaxPerOperation: sdkmath.NewInt(50), MaxBoundaryBurst: sdkmath.NewInt(200),
		Algorithm: types.WindowAlgorithm_WINDOW_ALGORITHM_ROLLING, Unit: types.WindowUnit_WINDOW_UNIT_BLOCKS, Window: 20, BucketWidth: 5,
		Refill: types.RefillRule_REFILL_RULE_EXPIRY,
	}
}

func version() types.ScopeVersion {
	normal, restricted := types.State_STATE_NORMAL, types.State_STATE_RESTRICTED
	return types.ScopeVersion{
		Scope: "pool/acme/main", EventVersion: 1, Handler: types.Handler{Address: addr("pool"), Code: "wasm/1"},
		Verifiers: []types.Handler{{Address: addr("verifier"), Code: "wasm/2"}},
		Actions: []types.Action{
			{Name: "swap", Permitted: []types.State{normal}, Budgets: []string{"out"}},
			{Name: "exit", Permitted: []types.State{normal, restricted}},
		},
		Budgets: []types.Budget{budget("out", "uusd")},
		Signals: []types.Signal{
			{Name: "price", SchemaVersion: 1, Unit: "usd", Producer: addr("producer"), Source: "x", MaxAgeSeconds: 60, MaxFutureSkewSeconds: 5, StaleState: restricted, ConflictState: restricted, History: 5},
		},
		Triggers: []types.Trigger{
			{Id: "high", Kind: types.TriggerKind_TRIGGER_KIND_ABOVE, Signal: "price", Bound: sdkmath.NewInt(10), ClearBound: sdkmath.NewInt(5), TargetState: restricted},
			{Id: "low", Kind: types.TriggerKind_TRIGGER_KIND_BELOW, Signal: "price", Bound: sdkmath.NewInt(1), ClearBound: sdkmath.NewInt(3), TargetState: restricted},
		},
		Recovery: types.RecoveryRule{
			Guardian: addr("guardian"), Requester: addr("requester"), Reconciler: addr("reconciler"),
			Authority: []string{addr("a"), addr("b")}, Threshold: 2, DelayBlocks: 10, ExpiryBlocks: 30, MinBlocksSinceTrip: 5,
		},
	}
}

func TestLoosens(t *testing.T) {
	exitOnly := types.State_STATE_EXIT_ONLY
	old := version().Complete(nil)
	require.NoError(t, old.Validate(types.DefaultParams(), addr("owner")))
	for name, c := range map[string]struct {
		change  func(*types.ScopeVersion)
		loosens []string
	}{
		"nothing":               {func(*types.ScopeVersion) {}, nil},
		"new code":              {func(v *types.ScopeVersion) { v.Handler.Code = "wasm/3" }, nil},
		"fewer verifiers":       {func(v *types.ScopeVersion) { v.Verifiers = nil }, nil},
		"authority reordered":   {func(v *types.ScopeVersion) { v.Recovery.Authority = []string{addr("b"), addr("a")} }, nil},
		"renamed action":        {func(v *types.ScopeVersion) { v.Actions[0].Name, v.Actions[0].Canonical = "swap2", "swap" }, nil},
		"blocked in restricted": {func(v *types.ScopeVersion) { v.Actions[1].Permitted = v.Actions[1].Permitted[:1] }, nil},
		"lower capacity":        {func(v *types.ScopeVersion) { v.Budgets[0].Capacity = sdkmath.NewInt(99) }, nil},
		"longer window":         {func(v *types.ScopeVersion) { v.Budgets[0].Window, v.Budgets[0].BucketWidth = 40, 10 }, nil},
		"first budget":          {func(v *types.ScopeVersion) { v.Actions[1].Budgets = []string{"out"} }, nil},
		"second cap":            {func(v *types.ScopeVersion) { addBudget(v, "more", "uusd") }, nil},
		"new trigger": {func(v *types.ScopeVersion) {
			v.Triggers = append(v.Triggers, v.Triggers[0])
			v.Triggers[2].Id = "higher"
		}, nil},
		"stricter bounds": {func(v *types.ScopeVersion) {
			v.Triggers[0].Bound, v.Triggers[0].ClearBound = sdkmath.NewInt(9), sdkmath.NewInt(4)
			v.Triggers[1].Bound, v.Triggers[1].ClearBound = sdkmath.NewInt(2), sdkmath.NewInt(4)
		}, nil},
		"longer delay": {func(v *types.ScopeVersion) { v.Recovery.DelayBlocks = 11 }, nil},

		"other handler":     {func(v *types.ScopeVersion) { v.Handler.Address = addr("other") }, []string{"handler"}},
		"another verifier":  {func(v *types.ScopeVersion) { v.Verifiers[0].Address = addr("other") }, []string{"verifiers"}},
		"parent":            {func(v *types.ScopeVersion) { v.Parent = "service/acme/top" }, []string{"parent"}},
		"permitted further": {func(v *types.ScopeVersion) { v.Actions[1].Permitted = append(v.Actions[1].Permitted, exitOnly) }, []string{"actions.exit.permitted"}},
		"new action": {func(v *types.ScopeVersion) {
			v.Actions = append(v.Actions, types.Action{Name: "x", Permitted: []types.State{1}})
		}, []string{"actions.x.permitted"}},
		"unprotected action": {func(v *types.ScopeVersion) { v.Actions = v.Actions[:1] }, []string{"actions.exit.removed"}},
		"swapped names": {func(v *types.ScopeVersion) {
			v.Actions[0].Name, v.Actions[0].Canonical = "exit", "swap"
			v.Actions[1].Name, v.Actions[1].Canonical = "swap", "exit"
		}, []string{"actions.exit.canonical", "actions.swap.canonical"}},
		"uncapped action":  {func(v *types.ScopeVersion) { v.Actions[0].Budgets = nil }, []string{"actions.swap.budgets"}},
		"another asset":    {func(v *types.ScopeVersion) { addBudget(v, "luna", "uluna") }, []string{"actions.swap.budgets"}},
		"higher capacity":  {func(v *types.ScopeVersion) { v.Budgets[0].Capacity = sdkmath.NewInt(101) }, []string{"budgets.out.capacity"}},
		"no operation cap": {func(v *types.ScopeVersion) { v.Budgets[0].MaxPerOperation = sdkmath.ZeroInt() }, []string{"budgets.out.max_per_operation"}},
		"shorter window":   {func(v *types.ScopeVersion) { v.Budgets[0].Window = 15 }, []string{"budgets.out.window"}},
		"faster refill":    {func(v *types.ScopeVersion) { v.Budgets[0].BucketWidth = 1 }, []string{"budgets.out.bucket_width"}},
		"crooked buckets":  {func(v *types.ScopeVersion) { v.Budgets[0].Window, v.Budgets[0].BucketWidth = 21, 7 }, []string{"budgets.out.bucket_width"}},
		"bigger burst":     {func(v *types.ScopeVersion) { v.Budgets[0].MaxBoundaryBurst = sdkmath.NewInt(201) }, []string{"budgets.out.max_boundary_burst"}},
		"seconds":          {func(v *types.ScopeVersion) { v.Budgets[0].Unit = types.WindowUnit_WINDOW_UNIT_SECONDS }, []string{"budgets.out.algorithm"}},
		"other producer":   {func(v *types.ScopeVersion) { v.Signals[0].Producer = addr("other") }, []string{"signals.price.source"}},
		"older data":       {func(v *types.ScopeVersion) { v.Signals[0].MaxAgeSeconds = 61 }, []string{"signals.price.max_age_seconds"}},
		"no trigger":       {func(v *types.ScopeVersion) { v.Triggers = v.Triggers[:1] }, []string{"triggers.low.removed"}},
		"higher bound":     {func(v *types.ScopeVersion) { v.Triggers[0].Bound = sdkmath.NewInt(11) }, []string{"triggers.high.bound"}},
		"easier to clear":  {func(v *types.ScopeVersion) { v.Triggers[1].ClearBound = sdkmath.NewInt(2) }, []string{"triggers.low.clear_bound"}},
		"shorter delay":    {func(v *types.ScopeVersion) { v.Recovery.DelayBlocks = 9 }, []string{"recovery.delay_blocks"}},
		"longer expiry":    {func(v *types.ScopeVersion) { v.Recovery.ExpiryBlocks = 31 }, []string{"recovery.expiry_blocks"}},
		"other guardian":   {func(v *types.ScopeVersion) { v.Recovery.Guardian = addr("other") }, []string{"recovery.roles"}},
		"lower threshold":  {func(v *types.ScopeVersion) { v.Recovery.Threshold = 1 }, []string{"recovery.roles"}},
		"other reconciler": {func(v *types.ScopeVersion) { v.Recovery.Reconciler = addr("other") }, []string{"recovery.reconciler"}},
		"tighter and looser": {func(v *types.ScopeVersion) {
			v.Budgets[0].Capacity, v.Recovery.ExpiryBlocks = sdkmath.NewInt(1), 31
		}, []string{"recovery.expiry_blocks"}},
	} {
		next := version()
		c.change(&next)
		next = next.Complete(&old)
		require.NoError(t, next.Validate(types.DefaultParams(), addr("owner")), name)
		require.Equal(t, c.loosens, types.Loosens(old, next), name)
	}
}

func addBudget(v *types.ScopeVersion, id, measure string) {
	v.Budgets = append(v.Budgets, budget(id, measure))
	v.Actions[0].Budgets = append(v.Actions[0].Budgets, id)
}

func TestRebaseFreesNothing(t *testing.T) {
	at := func(height int64) sdk.Context { return sdk.Context{}.WithBlockHeight(height) }
	b := budget("out", "uusd")
	u := types.NewUsage("pool/acme/main", b)
	for _, height := range []uint64{79, 84, 95, 100} {
		u.Add(height, sdkmath.NewInt(10))
	}
	u.Reserved = sdkmath.NewInt(7)
	for name, change := range map[string]func(*types.Budget){
		"same":       func(*types.Budget) {},
		"wider":      func(b *types.Budget) { b.BucketWidth = 10 },
		"longer":     func(b *types.Budget) { b.Window = 40 },
		"in time":    func(b *types.Budget) { b.Unit = types.WindowUnit_WINDOW_UNIT_SECONDS },
		"much wider": func(b *types.Budget) { b.Window, b.BucketWidth = 60, 60 },
	} {
		next := b
		change(&next)
		// 79 is in bucket 15, which ended before the window of 81 to 100.
		moved := u.Rebase(at(100).WithBlockTime(at(0).BlockTime()), next)
		require.Equal(t, int64(37), moved.Taken().Int64(), name)
	}
	require.Len(t, u.Buckets, 4, "the original is unchanged")
	next := b
	next.Window = 10
	require.Equal(t, int64(27), u.Rebase(at(100), next).Taken().Int64())
}

func TestRequestDigest(t *testing.T) {
	r := types.Request{Scope: "pool/acme/main", Action: "swap", Operation: "op", Amounts: []types.Amount{
		{Measure: "b", Amount: sdkmath.NewInt(1)}, {Measure: "a", Amount: sdkmath.NewInt(2)},
	}}
	digest := func(r types.Request, chain string) []byte {
		d, err := r.Digest(chain, "swap")
		require.NoError(t, err)
		return d
	}
	base := digest(r, "one")
	other := r
	other.Amounts = []types.Amount{r.Amounts[1], r.Amounts[0]}
	other.EvidenceRule = "v2"
	require.Equal(t, base, digest(other, "one"))
	require.Equal(t, "b", r.Amounts[0].Measure)
	require.NotEqual(t, base, digest(r, "two"))
	other.Leg = "leg"
	require.NotEqual(t, base, digest(other, "one"))
}
