package orders

import (
	"errors"
	"math"
	"math/bits"
	"time"
)

func tripPrice(startedAt, now time.Time, perMinute, unlock int64) (amount int64, free bool, err error) {
	seconds := now.Unix() - startedAt.Unix()
	if now.Nanosecond() < startedAt.Nanosecond() {
		seconds--
	}
	if seconds < 5 {
		return 0, true, nil
	}

	// Keep the full product for the division, even when it exceeds int64.
	high, low := bits.Mul64(uint64(seconds), uint64(perMinute))
	if high < 60 {
		minuteCost, _ := bits.Div64(high, low, 60)
		if minuteCost <= uint64(math.MaxInt64-unlock) {
			return unlock + int64(minuteCost), false, nil
		}
	}
	return 0, false, errors.New("trip price exceeds int64")
}
