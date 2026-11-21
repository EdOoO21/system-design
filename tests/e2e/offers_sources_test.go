//go:build integration

package e2e_test

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

func TestOfferRetryAfterUnbillableTariff(t *testing.T) {
	db := database(t)
	startWithUnlock := func(unlock int64) *fixture {
		return start(t, db, func(w http.ResponseWriter, r *http.Request, _ int) bool {
			switch r.URL.Path {
			case userPath:
				fmt.Fprint(w, `{"id":"u","has_subscription":false,"trusted":false}`)
			case tariffPath:
				fmt.Fprintf(w, `{"id":"centre","price_per_minute":60,"price_unlock":%d,"default_deposit":900}`, unlock)
			default:
				return false
			}
			return true
		})
	}
	f := startWithUnlock(math.MaxInt64)
	f.post("u", "retry", "s").problem(t, 503, "TARIFF_UNAVAILABLE")
	var rows int
	if err := db.QueryRow(context.Background(), "SELECT count(*) FROM offers").Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("saved rows after tariff failure: %d (%v)", rows, err)
	}

	// A fresh API instance reads the corrected tariff into an empty zone cache.
	restarted := startWithUnlock(300)
	o := restarted.post("u", "retry", "s").offer(t, 201)
	if o.Minute != 60 || o.Unlock != 300 || o.Deposit != 900 || o.Fallback {
		t.Fatalf("wrong offer after tariff recovery: %+v", o)
	}
}

func TestUnavailableAndMalformedSources(t *testing.T) {
	db := database(t)
	for _, tc := range []struct {
		path, code string
		malformed  string
	}{
		{scooterPath, "SCOOTERS_UNAVAILABLE", `{"id":"s","zone_id":"centre","charge":101}`},
		{tariffPath, "TARIFF_UNAVAILABLE", `{"id":"centre","price_per_minute":-3,"price_unlock":300,"default_deposit":900}`},
		{userPath, "", `{"id":"u","has_subscription":true}`},
	} {
		t.Run(tc.path[1:], func(t *testing.T) {
			var fault atomic.Int32
			f := start(t, db, func(w http.ResponseWriter, r *http.Request, _ int) bool {
				if r.URL.Path != tc.path {
					return false
				}
				switch fault.Load() {
				case 1:
					w.WriteHeader(503)
				case 2:
					fmt.Fprint(w, tc.malformed)
				case 3:
					w.WriteHeader(404)
				default:
					return false
				}
				return true
			})
			lastMode := int32(2)
			if tc.path == userPath {
				lastMode = 3
			}
			for mode := int32(1); mode <= lastMode; mode++ {
				fault.Store(mode)
				key := fmt.Sprintf("%s-%d", tc.path, mode)
				res := f.post("u", key, "s")
				if tc.path == userPath {
					o := res.offer(t, 201)
					if !o.Fallback || o.Unlock != 300 || o.Deposit != 900 || o.Minute != 100 {
						t.Fatalf("profile failure %d granted a benefit or lost fallback: %+v", mode, o)
					}
				} else {
					res.problem(t, 503, tc.code)
				}
			}
			if n := f.sources.count(tc.path); n != int(lastMode) {
				t.Fatalf("%d source calls for %d failures", n, lastMode)
			}
			fault.Store(0)
			// A temporary upstream error must leave its request key usable.
			key := tc.path + "-1"
			if tc.path == userPath {
				key = "fresh-profile"
			}
			o := f.post("u", key, "s").offer(t, 201)
			if o.Fallback || o.Minute != 100 || o.Unlock != 0 || o.Deposit != 0 {
				t.Fatalf("healthy sources gave %+v", o)
			}
		})
	}
}

func TestInformationSourceDeadline(t *testing.T) {
	db := database(t)
	for _, path := range []string{configPath, scooterPath, userPath, tariffPath} {
		t.Run(path[1:], func(t *testing.T) {
			duration := make(chan time.Duration, 4)
			f := start(t, db, func(w http.ResponseWriter, r *http.Request, _ int) bool {
				if r.URL.Path != path {
					return false
				}
				began := time.Now()
				select {
				case <-r.Context().Done():
				case <-time.After(2 * time.Second):
					w.WriteHeader(503)
				}
				duration <- time.Since(began)
				return true
			})
			r := f.post("u", path, "s")
			switch path {
			case configPath:
				if o := r.offer(t, 201); o.Minute != 100 || o.Fallback {
					t.Fatalf("wrong cold defaults: %+v", o)
				}
			case userPath:
				if o := r.offer(t, 201); !o.Fallback || o.Unlock != 300 || o.Deposit != 900 {
					t.Fatalf("wrong profile timeout fallback: %+v", o)
				}
			case scooterPath:
				r.problem(t, 503, "SCOOTERS_UNAVAILABLE")
			case tariffPath:
				r.problem(t, 503, "TARIFF_UNAVAILABLE")
			}
			select {
			case elapsed := <-duration:
				// Measure cancellation at the upstream, excluding the API and database round trips.
				if elapsed < 230*time.Millisecond || elapsed > 450*time.Millisecond {
					t.Fatalf("source cancelled after %s, expected the 300 ms deadline", elapsed)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("upstream did not observe a request deadline")
			}
			if n := f.sources.count(path); n != 1 {
				t.Fatalf("source was called %d times for one request", n)
			}
		})
	}
}

func TestIndependentSourcesRunInParallel(t *testing.T) {
	scooter, user := make(chan struct{}), make(chan struct{})
	f := start(t, database(t), func(w http.ResponseWriter, r *http.Request, _ int) bool {
		var peer chan struct{}
		switch r.URL.Path {
		case scooterPath:
			close(scooter)
			peer = user
		case userPath:
			close(user)
			peer = scooter
		default:
			return false
		}
		select {
		case <-peer:
			return false
		case <-r.Context().Done():
			return true
		}
	})
	o := f.post("u", "k", "s").offer(t, 201)
	if o.Fallback {
		t.Fatal("profile could not finish while scooter request was in flight")
	}
}

func TestSameZoneLoadsOnceDuringABurst(t *testing.T) {
	const n = 8
	release := make(chan struct{})
	f := start(t, database(t), func(w http.ResponseWriter, r *http.Request, _ int) bool {
		if r.URL.Path != tariffPath {
			return false
		}
		select {
		case <-release:
			return false
		case <-r.Context().Done():
			return true
		}
	})
	done := make(chan reply, n)
	for i := 0; i < n; i++ {
		go func(i int) { done <- f.post("u", fmt.Sprint(i), "s") }(i)
	}
	waitMetric(t, f, "rental_tariff_cache_total", n, `kind="miss"`)
	close(release)
	for i := 0; i < n; i++ {
		(<-done).offer(t, 201)
	}
	if calls := f.sources.count(tariffPath); calls != 1 {
		t.Fatalf("one zone was loaded %d times for %d simultaneous offers", calls, n)
	}
}
