package types

import (
	"fmt"
	"math/big"
	"math/rand"
	"strings"
	"testing"

	sdkmath "cosmossdk.io/math"
	"github.com/stretchr/testify/require"
)

func feed() Feed {
	return Feed{
		Id: "luna-usd", Version: 1, Base: "LUNA", Quote: "USD", Decimals: 6, MinValue: sdkmath.NewInt(1), MaxValue: sdkmath.NewInt(1_000_000_000),
		MaxAgeSeconds: 60, MaxAheadSeconds: 5, StaleAfterBlocks: 10, StaleAfterSeconds: 120, ActivationHeight: 1, Source: "fixture",
	}
}

func TestNormalize(t *testing.T) {
	for _, tc := range []struct {
		price    string
		decimals uint32
		want     string
	}{
		{"0.4321", 6, "432100"}, {"4321e-4", 6, "432100"}, {"0.43210", 6, "432100"}, {"4.321E-1", 6, "432100"}, {"00.4321", 6, "432100"},
		{"1", 0, "1"}, {"1.9999999", 6, "1999999"}, {"1.5e+3", 0, "1500"}, {"0.000001", 6, "1"}, {"123456789.123456789", 18, "123456789123456789000000000"},
		{new(big.Int).Lsh(big.NewInt(1), 128).String(), 0, "340282366920938463463374607431768211456"},
	} {
		got, err := Normalize(tc.price, tc.decimals)
		require.NoError(t, err, tc.price)
		require.Equal(t, tc.want, got.String(), tc.price)
	}
	for _, price := range []string{
		"", "-1", "+1", "0", "0.0000001", "NaN", "Inf", "1,5", " 1", "1 ", "0x10", "1.", ".5", "1e", "1e999", "1e99", "1_000", "1/2",
		strings.Repeat("9", 41), "340282366920938463463374607431768211457",
	} {
		_, err := Normalize(price, 6)
		if price == "340282366920938463463374607431768211457" {
			_, err = Normalize(price, 0)
		}
		require.Error(t, err, price)
	}
}

// Every way to write one number gives the same value.
func TestNormalizeNotations(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	for range 5000 {
		digits, places := fmt.Sprint(1+r.Int63n(1e12)), 1+r.Intn(8)
		padded := strings.Repeat("0", max(0, places+1-len(digits))) + digits
		plain := padded[:len(padded)-places] + "." + padded[len(padded)-places:]
		decimals := uint32(r.Intn(19))
		a, errA := Normalize(plain, decimals)
		b, errB := Normalize(fmt.Sprintf("%se-%d", digits, places), decimals)
		c, errC := Normalize(plain+"000", decimals)
		require.Equal(t, errA == nil, errB == nil)
		require.Equal(t, errA == nil, errC == nil)
		if errA == nil {
			require.Equal(t, a.String(), b.String())
			require.Equal(t, a.String(), c.String())
		}
	}
}

func TestCheckLimits(t *testing.T) {
	f := feed()
	at := func(observed int64, value int64) error {
		return f.Check(Report{Feed: f.Id, Version: 1, Value: sdkmath.NewInt(value), ObservedAt: observed}, 1000)
	}
	require.NoError(t, at(941, 1))
	require.Error(t, at(940, 1), "exactly max_age_seconds old")
	require.NoError(t, at(1005, 1))
	require.Error(t, at(1006, 1))
	require.NoError(t, at(1000, 1_000_000_000))
	require.Error(t, at(1000, 1_000_000_001))
	require.Error(t, at(1000, 0))
	require.Error(t, at(1<<63-1, 1))
	require.Error(t, at(-1<<63, 1))
	require.Error(t, f.Check(Report{Feed: f.Id, Version: 1, ObservedAt: 1000}, 1000), "no value")
	require.Error(t, f.Check(Report{Feed: f.Id, Version: 2, Value: sdkmath.OneInt(), ObservedAt: 1000}, 1000))
}

func TestStateLimits(t *testing.T) {
	f := feed()
	p := Price{Version: 1, AppliedHeight: 100, ObservedAt: 1000}
	require.Equal(t, PriceState_PRICE_STATE_FRESH, f.StateAt(p, 109, 1119))
	require.Equal(t, PriceState_PRICE_STATE_STALE, f.StateAt(p, 110, 1119))
	require.Equal(t, PriceState_PRICE_STATE_STALE, f.StateAt(p, 109, 1120))
	require.Equal(t, PriceState_PRICE_STATE_STALE, f.StateAt(p, 99, 1000))
	f.Version = 2
	require.Equal(t, PriceState_PRICE_STATE_UNINITIALIZED, f.StateAt(p, 101, 1001))
}

func TestFeedValidate(t *testing.T) {
	require.NoError(t, feed().Validate())
	for name, change := range map[string]func(*Feed){
		"id": func(f *Feed) { f.Id = "" }, "long id": func(f *Feed) { f.Id = strings.Repeat("a", 33) },
		"version": func(f *Feed) { f.Version = 0 }, "base": func(f *Feed) { f.Base = " LUNA" }, "same assets": func(f *Feed) { f.Quote = f.Base },
		"source": func(f *Feed) { f.Source = "" }, "decimals": func(f *Feed) { f.Decimals = 19 }, "activation": func(f *Feed) { f.ActivationHeight = -1 },
		"no minimum": func(f *Feed) { f.MinValue = sdkmath.Int{} }, "zero minimum": func(f *Feed) { f.MinValue = sdkmath.ZeroInt() },
		"bounds": func(f *Feed) { f.MaxValue = sdkmath.ZeroInt() }, "huge": func(f *Feed) { f.MaxValue = maxValue.AddRaw(1) },
		"age": func(f *Feed) { f.MaxAgeSeconds = 0 }, "ahead": func(f *Feed) { f.MaxAheadSeconds = maxSeconds + 1 },
		"stale blocks": func(f *Feed) { f.StaleAfterBlocks = 0 }, "stale seconds": func(f *Feed) { f.StaleAfterSeconds = 0 },
		"too many stale blocks": func(f *Feed) { f.StaleAfterBlocks = maxStaleBlocks + 1 },
		"hidden move":           func(f *Feed) { f.HiddenMoveBps = maxHiddenMove + 1 },
	} {
		f := feed()
		change(&f)
		require.Error(t, f.Validate(), name)
	}
}

func TestSlot(t *testing.T) {
	// The largest reports that can pass fit into the slot.
	var s PriceSlot
	for i := range MaxFeeds {
		s.Reports = append(s.Reports, Report{Feed: fmt.Sprintf("%s%d", strings.Repeat("f", maxFeedID-1), i), Version: 1 << 40, Value: maxValue, ObservedAt: 1 << 40})
	}
	b, err := s.Marshal()
	require.NoError(t, err)
	require.LessOrEqual(t, len(b), MaxSlotBytes)
	got, err := DecodeSlot(b)
	require.NoError(t, err)
	require.Len(t, got, MaxFeeds)

	for name, change := range map[string]func(*PriceSlot){
		"repeated": func(s *PriceSlot) { s.Reports[1] = s.Reports[0] },
		"order":    func(s *PriceSlot) { s.Reports[0], s.Reports[1] = s.Reports[1], s.Reports[0] },
		"too many": func(s *PriceSlot) { s.Reports = append(s.Reports, Report{Feed: "g", Value: sdkmath.OneInt()}) },
	} {
		bad := PriceSlot{Reports: append([]Report{}, s.Reports...)}
		change(&bad)
		b, err := bad.Marshal()
		require.NoError(t, err)
		_, err = DecodeSlot(b)
		require.Error(t, err, name)
	}
	_, err = DecodeSlot(append(b, 0x78, 1))
	require.Error(t, err, "unknown field")
	_, err = DecodeSlot(make([]byte, MaxSlotBytes+1))
	require.Error(t, err)
}
