//go:build integration

package e2e_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/EdOoO21/system-design/internal/offers"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestNewOffersPersistTheirOwnTerms(t *testing.T) {
	db := database(t)
	ctx := context.Background()
	f := start(t, db, func(w http.ResponseWriter, r *http.Request, call int) bool {
		switch {
		case r.URL.Path == scooterPath && call > 1:
			fmt.Fprint(w, `{"id":"s","zone_id":"north","charge":80}`)
		case r.URL.Path == userPath && call > 1:
			w.WriteHeader(http.StatusServiceUnavailable)
		case r.URL.Path == tariffPath && r.URL.Query().Get("id") == "north":
			fmt.Fprint(w, `{"id":"north","price_per_minute":240,"price_unlock":500,"default_deposit":1200}`)
		default:
			return false
		}
		return true
	})
	first := f.post("owner", "s").offer(t)
	second := f.post("owner", "s").offer(t)
	if first.ID == second.ID {
		t.Fatalf("repeated request returned the same offer %s", first.ID)
	}
	if first.Minute != 100 || first.Unlock != 0 || first.Deposit != 0 || first.Fallback {
		t.Fatalf("first offer with profile benefits: %+v", first)
	}
	if second.Minute != 240 || second.Unlock != 500 || second.Deposit != 1200 || !second.Fallback {
		t.Fatalf("new zone and unavailable profile: %+v", second)
	}

	f.api.Close()
	restarted := start(t, db, nil)
	if fresh := restarted.post("owner", "s").offer(t); fresh.ID == first.ID || fresh.ID == second.ID {
		t.Fatalf("restarted API reused offer %s", fresh.ID)
	}
	// Both previously issued sets of terms are still available to the orders module.
	tx := transaction(t, restarted.db)
	for _, tc := range []struct {
		o    offer
		zone string
	}{{first, "centre"}, {second, "north"}} {
		o := tc.o
		locked, err := (offers.Store{}).LockForStart(ctx, tx, o.ID, "owner")
		if err != nil {
			t.Fatal(err)
		}
		if locked.ID != o.ID || locked.ScooterID != "s" || locked.ZoneID != tc.zone ||
			locked.PricePerMinute != o.Minute || locked.PriceUnlock != o.Unlock || locked.Deposit != o.Deposit ||
			locked.UserFallback != o.Fallback || !locked.ExpiresAt.Equal(o.Expires) {
			t.Fatalf("saved terms %+v differ from HTTP offer %+v for zone %q", locked, o, tc.zone)
		}
	}
}

func TestOfferLifetimeStartsAtWrite(t *testing.T) {
	f := start(t, database(t), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tx := transaction(t, f.db)
	if _, err := tx.Exec(ctx, "LOCK TABLE offers IN SHARE MODE"); err != nil {
		t.Fatal(err)
	}
	pending := make(chan reply, 1)
	go func() { pending <- f.post("owner", "s") }()

	beforeRelease := awaitBlockedOfferWrite(t, ctx, tx, pending)
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	var o offer
	select {
	case r := <-pending:
		o = r.offer(t)
	case <-ctx.Done():
		t.Fatal("POST /offers did not finish after releasing the lock")
	}
	var created, expires, after time.Time
	err := f.db.QueryRow(ctx, "SELECT created_at, expires_at, clock_timestamp() FROM offers WHERE id=$1", o.ID).Scan(&created, &expires, &after)
	if err != nil {
		t.Fatal(err)
	}
	if created.Before(beforeRelease) || created.After(after) || expires.Sub(created) != 120*time.Second || !expires.Equal(o.Expires) {
		t.Fatalf("write window [%v, %v], created %v, DB expiry %v, HTTP expiry %v", beforeRelease, after, created, expires, o.Expires)
	}
}

// Read the database clock after the writer starts waiting for this transaction's lock.
func awaitBlockedOfferWrite(t *testing.T, ctx context.Context, tx pgx.Tx, pending <-chan reply) time.Time {
	t.Helper()
	for {
		var observed time.Time
		err := tx.QueryRow(ctx, `SELECT clock_timestamp() FROM pg_locks
			WHERE relation = 'offers'::regclass AND mode = 'RowExclusiveLock' AND NOT granted
			LIMIT 1`).Scan(&observed)
		if err == nil {
			return observed
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("observe blocked offer insert: %v", err)
		}
		select {
		case r := <-pending:
			t.Fatalf("request finished before reaching the lock: HTTP %d %s", r.status, r.body)
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func TestAdditionalHeadersDoNotReplayOffers(t *testing.T) {
	f := start(t, database(t), func(w http.ResponseWriter, r *http.Request, call int) bool {
		if r.URL.Path == scooterPath && call == 4 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		}
		return false
	})
	headers := http.Header{"Idempotency-Key": {"same"}, "X-Request-Id": {"same"}}
	firstBody := []byte(`{"scooter_id":"s1"}`)
	ids := make(map[uuid.UUID]bool)
	for _, body := range [][]byte{firstBody, firstBody, []byte(`{"scooter_id":"s2"}`)} {
		o := f.raw("u", body, headers).offer(t)
		if ids[o.ID] {
			t.Fatalf("headers caused offer %s to be reused", o.ID)
		}
		ids[o.ID] = true
	}
	f.raw("u", firstBody, headers).problem(t, 503, "SCOOTERS_UNAVAILABLE")
}

func TestConcurrentOfferCreation(t *testing.T) {
	db := database(t)
	instances := []*fixture{start(t, db, nil), start(t, db, nil)}
	const n = 12
	release, results := make(chan struct{}), make(chan reply, n)
	for i := 0; i < n; i++ {
		go func(f *fixture) {
			<-release
			results <- f.post("u", "s")
		}(instances[i%len(instances)])
	}
	close(release)
	ids := make(map[uuid.UUID]bool)
	for i := 0; i < n; i++ {
		o := (<-results).offer(t)
		if ids[o.ID] {
			t.Fatalf("concurrent requests shared offer %s", o.ID)
		}
		ids[o.ID] = true
	}

	rows, err := db.Query(context.Background(), "SELECT id FROM offers WHERE user_id=$1 AND scooter_id=$2", "u", "s")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		if !ids[id] {
			t.Fatalf("saved offer %s was never returned", id)
		}
		delete(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(ids) != 0 {
		t.Fatalf("HTTP returned offers missing from the database: %v", ids)
	}
}

func TestLockForStart(t *testing.T) {
	f := start(t, database(t), nil)
	o := f.post("owner", "scooter").offer(t)
	f.expire(t, o.ID)
	ctx := context.Background()
	store := offers.Store{}
	tx := transaction(t, f.db)
	locked, err := store.LockForStart(ctx, tx, o.ID, "owner")
	if err != nil {
		t.Fatalf("lock expired offer: %v", err)
	}
	if locked.ID != o.ID || locked.ScooterID != "scooter" || locked.ZoneID != "centre" ||
		locked.PricePerMinute != o.Minute || locked.PriceUnlock != o.Unlock || locked.Deposit != o.Deposit ||
		locked.UserFallback != o.Fallback || !locked.ExpiresAt.Equal(o.Expires.Add(-3*time.Minute)) {
		t.Fatalf("wrong locked snapshot: %+v", locked)
	}

	other := transaction(t, f.db)
	if _, err := other.Exec(ctx, "SET LOCAL lock_timeout='500ms'"); err != nil {
		t.Fatal(err)
	}
	for _, req := range []struct {
		id   uuid.UUID
		user string
	}{{o.ID, "another"}, {uuid.New(), "owner"}} {
		if _, err := store.LockForStart(ctx, other, req.id, req.user); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("lock %s by %s: got %v, want pgx.ErrNoRows", req.id, req.user, err)
		}
	}

	_, err = other.Exec(ctx, "SELECT id FROM offers WHERE id=$1 FOR UPDATE NOWAIT", o.ID)
	var pe *pgconn.PgError
	if !errors.As(err, &pe) || pe.Code != "55P03" {
		t.Fatalf("competing transaction obtained the lock or failed unexpectedly: %v", err)
	}
}

func TestInvalidOfferRequestAndDatabaseFailure(t *testing.T) {
	f := start(t, database(t), nil)
	const body = `{"scooter_id":"s1"}`
	for _, tc := range []struct{ user, body string }{
		{"", body}, {"u", `{}`}, {"u", `{`}, {"u", `{"scooter_id":""}`},
		{"u", `{"scooter_id":10}`}, {"u", body + body},
		{"u\xff", body}, {"u", "{\"scooter_id\":\"s\xff\"}"},
	} {
		f.raw(tc.user, []byte(tc.body), nil).problem(t, 400, "")
	}
	f.db.Close()
	f.post("u", "s1").problem(t, 503, "")
}

// The API has two seconds from the start of the request. The client allows a
// further 700 ms for local scheduling and delivery of the error response.
func beginOfferBody(t *testing.T, f *fixture) (*io.PipeWriter, <-chan reply) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2700*time.Millisecond)
	t.Cleanup(cancel)
	reader, writer := io.Pipe()
	t.Cleanup(func() { writer.Close() })
	pending := make(chan reply, 1)
	go func() { pending <- f.request(ctx, "owner", reader, nil) }()
	if _, err := io.WriteString(writer, `{"scooter_id":`); err != nil {
		t.Fatal(err)
	}
	return writer, pending
}

func TestIncompleteOfferBodyTimesOutAndRecovers(t *testing.T) {
	f := start(t, database(t), nil)
	began := time.Now()
	body, pending := beginOfferBody(t, f)
	select {
	case r := <-pending:
		r.problem(t, http.StatusRequestTimeout, "REQUEST_TIMEOUT")
	case <-time.After(4 * time.Second):
		t.Fatal("incomplete request did not return an HTTP response")
	}
	body.Close()
	if elapsed := time.Since(began); elapsed < 1700*time.Millisecond {
		t.Fatalf("incomplete request expired after %s, expected two seconds", elapsed)
	}

	var count int
	if err := f.db.QueryRow(t.Context(), "SELECT count(*) FROM offers").Scan(&count); err != nil || count != 0 {
		t.Fatalf("offers after incomplete request: %d (%v)", count, err)
	}
	f.post("owner", "s").offer(t)
}

func TestOfferWriteTimeoutAndRecovery(t *testing.T) {
	f := start(t, database(t), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tx := transaction(t, f.db)
	if _, err := tx.Exec(ctx, "LOCK TABLE offers IN SHARE MODE"); err != nil {
		t.Fatal(err)
	}
	// Reads are possible, but the database cannot insert an offer while this lock is held.
	body, pending := beginOfferBody(t, f)
	// Spend part of the same two-second request budget receiving valid JSON.
	time.Sleep(1200 * time.Millisecond)
	if _, err := io.WriteString(body, `"s"}`); err != nil {
		t.Fatal(err)
	}
	body.Close()
	awaitBlockedOfferWrite(t, ctx, tx, pending)
	select {
	case r := <-pending:
		r.problem(t, http.StatusServiceUnavailable, "DATABASE_UNAVAILABLE")
	case <-ctx.Done():
		t.Fatal("POST /offers did not report database unavailability")
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	// A second table lock waits behind any still-pending insert from the failed request.
	check := transaction(t, f.db)
	if _, err := check.Exec(ctx, "LOCK TABLE offers IN SHARE MODE"); err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := check.QueryRow(ctx, "SELECT count(*) FROM offers WHERE user_id=$1 AND scooter_id=$2", "owner", "s").Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("failed POST /offers inserted %d rows", rows)
	}
	if err := check.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	f.post("owner", "s").offer(t)
}
