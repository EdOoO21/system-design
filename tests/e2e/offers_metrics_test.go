//go:build integration

package e2e_test

import (
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

func (f *fixture) metric(t *testing.T, name string, labels ...string) (float64, bool) {
	t.Helper()
	res, err := f.api.Client().Get(f.api.URL + "/test-metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("read metrics: HTTP %d (%v)", res.StatusCode, err)
	}
	for _, line := range strings.Split(string(b), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 || strings.SplitN(fields[0], "{", 2)[0] != name {
			continue
		}
		matches := true
		for _, label := range labels {
			if !strings.Contains(fields[0], label) {
				matches = false
			}
		}
		if matches {
			value, err := strconv.ParseFloat(fields[1], 64)
			if err != nil {
				t.Fatal(err)
			}
			return value, true
		}
	}
	return 0, false
}

func waitMetric(t *testing.T, f *fixture, name string, want float64, labels ...string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		value, found := f.metric(t, name, labels...)
		if found && value == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("metric %s%v = %v (found %v), want %v", name, labels, value, found, want)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestOfferSourceMetrics(t *testing.T) {
	f := start(t, database(t), func(w http.ResponseWriter, r *http.Request, _ int) bool {
		switch r.URL.Path {
		case configPath:
			fmt.Fprint(w, `{"surge":"8","low_charge_discount":"0.5","tariff_cache_ttl_seconds":0}`)
		case userPath:
			w.WriteHeader(503)
		default:
			return false
		}
		return true
	})
	for _, key := range []string{"a", "b"} {
		o := f.post("u", key, "s").offer(t, 201)
		if o.Minute != 100 || !o.Fallback {
			t.Fatalf("invalid cold config or profile failure changed the quote: %+v", o)
		}
	}
	waitMetric(t, f, "rental_config_defaults", 1)
	waitMetric(t, f, "rental_user_fallback_total", 2)
	waitMetric(t, f, "rental_tariff_cache_total", 1, `kind="hit"`)
	waitMetric(t, f, "rental_tariff_cache_total", 1, `kind="miss"`)
}
