package cost

import (
	"math"
	"testing"
)

func TestLimitsRejectInfinity(t *testing.T) {
	for _, limits := range []Limits{
		{RunUSD: math.Inf(1), DailyUSD: 3},
		{RunUSD: 0.5, DailyUSD: math.Inf(1)},
		{RunUSD: 0.5, TotalUSD: math.Inf(1)},
	} {
		if _, err := NewMeter("invalid", flashRates, limits, newLedger(t), fixedClock); err == nil {
			t.Errorf("non-finite spending limit accepted: %+v", limits)
		}
	}
}
