//go:build integration

package e2e_test

import (
	"fmt"
	"net/http"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

func TestTariffTTLDoesNotSlideAndExpiredFailureIsVisible(t *testing.T) {
	var outage atomic.Bool
	f := start(t, database(t), func(w http.ResponseWriter, r *http.Request, _ int) bool {
		switch {
		case r.URL.Path == configPath:
			fmt.Fprint(w, config("1", 2))
		case r.URL.Path == tariffPath && outage.Load():
			w.WriteHeader(503)
		default:
			return false
		}
		return true
	})
	f.post("u", "initial", "s").offer(t, 201)
	loaded := time.Now()
	outage.Store(true)
	time.Sleep(time.Until(loaded.Add(1200 * time.Millisecond)))
	f.post("u", "cached", "s").offer(t, 201)
	time.Sleep(time.Until(loaded.Add(2150 * time.Millisecond)))
	f.post("u", "expired", "s").problem(t, 503, "TARIFF_UNAVAILABLE")
	if expiry, found := f.metric(t, "rental_tariff_cache_total", `kind="expiry"`); !found || expiry < 1 {
		t.Fatalf("expired tariff was not counted: %v (found %v)", expiry, found)
	}
	outage.Store(false)
	f.post("u", "expired", "s").offer(t, 201)
	if n := f.sources.count(tariffPath); n != 3 {
		t.Fatalf("want initial load, failed reload, successful reload; got %d calls", n)
	}
}

func TestTariffLRUEvictionAndColdRestart(t *testing.T) {
	db := database(t)
	hook := func(w http.ResponseWriter, r *http.Request, _ int) bool {
		if r.URL.Path != scooterPath {
			return false
		}
		id := r.URL.Query().Get("id")
		fmt.Fprintf(w, `{"id":%q,"zone_id":%q,"charge":60}`, id, id)
		return true
	}
	f := start(t, db, hook)
	for i := 0; i < 1000; i++ {
		zone := strconv.Itoa(i)
		f.post("u", zone, zone).offer(t, 201)
	}
	f.post("u", "touch", "0").offer(t, 201)
	f.post("u", "new", "1000").offer(t, 201)
	f.post("u", "hot", "0").offer(t, 201)
	if n := f.sources.count(tariffPath); n != 1001 {
		t.Fatalf("recently read tariff was not retained: %d loads", n)
	}
	f.post("u", "evicted", "1").offer(t, 201)
	if n := f.sources.count(tariffPath); n != 1002 {
		t.Fatalf("least recently used zone was not evicted: %d loads", n)
	}
	restarted := start(t, db, hook)
	restarted.post("u", "restart", "1").offer(t, 201)
	if n := restarted.sources.count(tariffPath); n != 1 {
		t.Fatalf("cold process used the previous process's cache: %d loads", n)
	}
}

// A blocked scooter call straddles the actual minute refresh, while a second instance
// receives a malformed update. The two cases share a single minute of wall time.
func TestConfigRefreshKeepsSnapshotsAndLastGood(t *testing.T) {
	t.Parallel()
	db := database(t)
	refreshing, publish := make(chan time.Time, 1), make(chan struct{})
	initialLoad := make(chan time.Time, 1)
	scooterBlocked, finishScooter := make(chan struct{}), make(chan struct{})
	var updated atomic.Bool
	f := start(t, db, func(w http.ResponseWriter, r *http.Request, call int) bool {
		id := r.URL.Query().Get("id")
		switch r.URL.Path {
		case configPath:
			if call == 1 {
				initialLoad <- time.Now()
				fmt.Fprint(w, config("2", 600))
				return true
			}
			if call == 2 {
				refreshing <- time.Now()
				select {
				case <-publish:
				case <-r.Context().Done():
					return true
				}
			}
			fmt.Fprint(w, `{"surge":"3","low_charge_discount":"0.5","tariff_cache_ttl_seconds":1}`)
		case scooterPath:
			zone := "snapshot-zone"
			if id == "in-flight" {
				close(scooterBlocked)
				select {
				case <-finishScooter:
				case <-r.Context().Done():
					return true
				}
			}
			if id == "probe" {
				zone = "probe-zone"
			}
			fmt.Fprintf(w, `{"id":%q,"zone_id":%q,"charge":27}`, id, zone)
		case tariffPath:
			price := 100
			if updated.Load() {
				price = 500
			}
			fmt.Fprintf(w, `{"id":%q,"price_per_minute":%d,"price_unlock":300,"default_deposit":900}`, id, price)
		default:
			return false
		}
		return true
	})
	good := start(t, db, func(w http.ResponseWriter, r *http.Request, n int) bool {
		if r.URL.Path != configPath {
			return false
		}
		if n == 1 {
			fmt.Fprint(w, config("4", 600))
		} else {
			fmt.Fprint(w, config("9", 0))
		}
		return true
	})
	if o := f.post("u", "seed", "seed").offer(t, 201); o.Minute != 200 {
		t.Fatalf("initial price %d", o.Minute)
	}
	if o := good.post("u", "last-good-seed", "normal").offer(t, 201); o.Minute != 400 {
		t.Fatalf("second instance's initial price %d", o.Minute)
	}
	select {
	case refreshed := <-refreshing:
		if period := refreshed.Sub(<-initialLoad); period < 59*time.Second || period > 68*time.Second {
			t.Fatalf("config refresh interval %v; want one minute", period)
		}
	case <-time.After(70 * time.Second):
		t.Fatal("no minute refresh")
	}
	pending := make(chan reply, 1)
	go func() { pending <- f.post("u", "pending", "in-flight") }()
	select {
	case <-scooterBlocked:
	case <-time.After(time.Second):
		t.Fatal("pending quote did not reach scooter source")
	}
	updated.Store(true)
	close(publish)
	// Wait for publication through ordinary offers. Probes use a different zone.
	for i := 0; ; i++ {
		o := f.post("u", fmt.Sprintf("probe-%d", i), "probe").offer(t, 201)
		if o.Minute == 750 {
			break
		}
		select {
		case r := <-pending:
			t.Fatalf("refresh never became visible during pending quote: HTTP %d %s", r.status, r.body)
		default:
		}
	}
	close(finishScooter)
	if o := (<-pending).offer(t, 201); o.Minute != 200 {
		t.Fatalf("in-flight quote combined settings from two snapshots: %+v", o)
	}
	if o := f.post("u", "new-ttl", "seed").offer(t, 201); o.Minute != 750 {
		t.Fatalf("shorter TTL did not invalidate the old zone tariff: %+v", o)
	}
	waitMetric(t, good, "rental_source_duration_seconds_count", 1, `source="configs"`, `result="false"`)
	if o := good.post("u", "after-bad-reload", "normal").offer(t, 201); o.Minute != 400 {
		t.Fatalf("invalid update replaced last good config: %+v", o)
	}
}
