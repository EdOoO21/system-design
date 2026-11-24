package offers

import (
	"errors"
	"math"
	"regexp"

	"github.com/shopspring/decimal"
)

// Parse fixed-point decimals. The source client's body limit bounds their size.
var coefficient = regexp.MustCompile(`^[0-9]+([.][0-9]+)?$`)
var errPrice = errors.New("invalid tariff or coefficient")

// PostgreSQL 17 timestamptz covers Julian days [0, 109203528).
// This is the largest possible number of whole seconds between two finite timestamps.
const maxTripSeconds = 109_203_528*24*60*60 - 1

func factors(surge, discount string) (decimal.Decimal, decimal.Decimal, error) {
	if !coefficient.MatchString(surge) || !coefficient.MatchString(discount) {
		return decimal.Zero, decimal.Zero, errPrice
	}
	s, _ := decimal.NewFromString(surge)
	d, _ := decimal.NewFromString(discount)
	if !s.IsPositive() || !d.IsPositive() || d.GreaterThan(decimal.NewFromInt(1)) {
		return s, d, errPrice
	}
	return s, d, nil
}

// Price returns the agreed minute, unlock and deposit amounts in kopecks.
func Price(minute, unlock, deposit int64, charge int, surge, discount string, subscribed, trusted bool) (int64, int64, int64, error) {
	s, d, err := factors(surge, discount)
	if err != nil || minute < 0 || unlock < 0 || deposit < 0 || charge < 0 || charge > 100 {
		return 0, 0, 0, errPrice
	}
	p := decimal.NewFromInt(minute).Mul(s).Floor()
	if charge < 28 {
		p = p.Mul(d).Floor()
	}
	if subscribed {
		unlock = 0
	}
	maxMinuteCost, _ := p.Mul(decimal.NewFromInt(maxTripSeconds)).QuoRem(decimal.NewFromInt(60), 0)
	if maxMinuteCost.GreaterThan(decimal.NewFromInt(math.MaxInt64 - unlock)) {
		return 0, 0, 0, errPrice
	}
	if trusted {
		deposit = 0
	}
	return p.IntPart(), unlock, deposit, nil
}
