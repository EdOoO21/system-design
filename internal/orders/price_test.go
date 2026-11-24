package orders

import (
	"math"
	"testing"
	"time"
)

func TestTripPrice(t *testing.T) {
	start := time.Unix(0, 700_000_000)
	tests := []struct {
		name      string
		elapsed   time.Duration
		perMinute int64
		unlock    int64
		want      int64
		free      bool
	}{
		{"clock went backwards", -time.Second, 1800, 4500, 0, true},
		{"just before threshold", 5*time.Second - time.Nanosecond, 1800, 4500, 0, true},
		{"threshold", 5 * time.Second, 1800, 4500, 4650, false},
		{"ADR example", 125 * time.Second, 1800, 4500, 8250, false},
		{"round down", 5*time.Second + 999*time.Millisecond, 125, 4, 14, false},
		{"large intermediate product", time.Minute, math.MaxInt64, 0, math.MaxInt64, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			amount, free, err := tripPrice(start, start.Add(tt.elapsed), tt.perMinute, tt.unlock)
			if err != nil || amount != tt.want || free != tt.free {
				t.Fatalf("got (%d, %t, %v), want (%d, %t, nil)", amount, free, err, tt.want, tt.free)
			}
		})
	}
	if _, _, err := tripPrice(start, start.Add(time.Minute), math.MaxInt64, 1); err == nil {
		t.Fatal("expected an error for a price outside int64")
	}
}
