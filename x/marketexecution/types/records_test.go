package types

import (
	"math/rand"
	"testing"

	sdkmath "cosmossdk.io/math"
	"github.com/stretchr/testify/require"
)

// TestLegsStayWithinTheOrder fills orders in random parts, also with lots and
// prices that the owner did not sign. The matcher asks for none of those, so
// this check is the last one if it ever does.
func TestLegsStayWithinTheOrder(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	m := Market{BaseDenom: "ubase", QuoteDenom: "uquote", Lot: sdkmath.NewInt(7), Tick: sdkmath.NewInt(3)}
	accepted, refused := 0, 0
	for range 20_000 {
		o := Order{Id: "o", Spent: sdkmath.ZeroInt(), Received: sdkmath.ZeroInt(), Fee: sdkmath.ZeroInt(), Terms: OrderPayload{
			Side: Side(1 + r.Intn(2)), Lots: uint64(1 + r.Intn(50)), Price: uint64(1 + r.Intn(50)), Fee: FeeTerms{Bps: uint32(r.Intn(int(BasisPoints) + 1))},
		}}
		o.Terms.MinLots = uint64(r.Intn(int(o.Terms.Lots) + 1))
		most, err := o.Terms.MaxDebit(m)
		require.NoError(t, err)
		for range 8 {
			lots, price := uint64(r.Intn(int(o.Terms.Lots)+3)), uint64(1+r.Intn(60))
			allowed := lots > 0 && lots <= o.Left() && lots >= min(o.Terms.MinLots, o.Left()) &&
				(o.Terms.Side == Side_SIDE_BUY && price <= o.Terms.Price || o.Terms.Side == Side_SIDE_SELL && price >= o.Terms.Price)
			leg, err := o.Leg(m, lots, price)
			if (err == nil) != allowed {
				t.Fatalf("%d lots at %d of %+v: %v", lots, price, o, err)
			}
			if err != nil {
				refused++
				continue
			}
			accepted++
			o.Filled += lots
			o.Spent, o.Received, o.Fee = o.Spent.Add(leg.Gives.Amount), o.Received.Add(leg.Gets.Amount), o.Fee.Add(leg.Fee)
			if leg.Fee.IsNegative() || !o.Fee.Equal(o.Spent.MulRaw(int64(o.Terms.Fee.Bps)).QuoRaw(int64(BasisPoints))) {
				t.Fatalf("fee %s of %s at %d", o.Fee, o.Spent, o.Terms.Fee.Bps)
			}
			if o.Spent.Add(o.Fee).GT(most.Amount) || leg.Gives.Denom != most.Denom {
				t.Fatalf("%+v took more than %s", o, most)
			}
		}
	}
	require.Greater(t, accepted, 5_000)
	require.Greater(t, refused, 5_000)
}
