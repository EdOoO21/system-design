package unit_test

import (
	"math"
	"testing"

	"github.com/EdOoO21/system-design/internal/offers"
)

func TestPrice(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		base                    int64
		charge                  int
		surge, discount         string
		subscribed, trusted     bool
		minute, unlock, deposit int64
	}{
		{"regular", 100, 99, "1.25", "0.5", false, false, 125, 4500, 10000},
		// 11 * 1.18 = 12.98 -> 12; 12 * 0.79 = 9.48 -> 9.
		// Rounding only once would give floor(10.2542) = 10.
		{"round after each factor at 27 percent", 11, 27, "1.18", "0.79", false, false, 9, 4500, 10000},
		{"no discount at 28 percent", 11, 28, "1.18", "0.79", false, false, 12, 4500, 10000},
		{"subscription", 100, 100, "1", "1", true, false, 100, 0, 10000},
		{"trusted", 100, 0, "1", "0.5", false, true, 50, 4500, 0},
		{"both benefits", 100, 1, "1", "1", true, true, 100, 0, 0},
		{"decimal cents", 100, 100, "0.29", "1", false, false, 29, 4500, 10000},
		{"beyond float64 integer precision", 9007199254740993, 100, "1", "1", false, false, 9007199254740993, 4500, 10000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, u, d, err := offers.Price(tc.base, 4500, 10000, tc.charge, tc.surge, tc.discount, tc.subscribed, tc.trusted)
			if err != nil || m != tc.minute || u != tc.unlock || d != tc.deposit {
				t.Fatalf("Price = (%d, %d, %d, %v), want (%d, %d, %d, nil)", m, u, d, err, tc.minute, tc.unlock, tc.deposit)
			}
		})
	}
}

func TestPriceRejectsInt64Overflow(t *testing.T) {
	if _, _, _, err := offers.Price(1<<62, 0, 0, 50, "2", "1", false, false); err == nil {
		t.Fatal("accepted final price of 2^63 kopecks")
	}
}

func TestPriceAtFirstPaidSecond(t *testing.T) {
	for _, tc := range []struct {
		name               string
		base, unlock       int64
		surge, discount    string
		subscribed, wantOK bool
	}{
		{"one kopeck above maximum fare", 60, math.MaxInt64 - 4, "1", "1", false, false},
		{"exact maximum fare", 60, math.MaxInt64 - 5, "1", "1", false, true},
		{"subscription waives unlock", 60, math.MaxInt64, "1", "1", true, true},
		// Successive floors give 12 then 11 kopecks/minute. At five seconds only the unlock fee is due.
		{"rounded minute below twelve", 11, math.MaxInt64, "1.18", "0.97", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, _, err := offers.Price(tc.base, tc.unlock, 900, 27, tc.surge, tc.discount, tc.subscribed, false)
			if (err == nil) != tc.wantOK {
				t.Fatalf("Price error = %v, want accepted = %t", err, tc.wantOK)
			}
		})
	}
}
