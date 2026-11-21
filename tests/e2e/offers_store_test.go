//go:build integration

package e2e_test

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/EdOoO21/system-design/internal/offers"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestOfferReplayAndReuse(t *testing.T) {
	db := database(t)
	f := start(t, db, nil)
	original := f.post("Ира", "ключ", "самокат-1").offer(t, 201)
	ctx := context.Background()
	var expires time.Time
	var lifetime float64
	if err := db.QueryRow(ctx, "SELECT expires_at, extract(epoch FROM expires_at-created_at) FROM offers WHERE id=$1", original.ID).Scan(&expires, &lifetime); err != nil {
		t.Fatal(err)
	}
	if !expires.Equal(original.Expires) || lifetime != 120 {
		t.Fatalf("DB expiry %v, lifetime %v seconds, HTTP expiry %v", expires, lifetime, original.Expires)
	}

	// A fresh API instance must recover the saved response even during a source outage.
	afterRestart := start(t, db, func(w http.ResponseWriter, _ *http.Request, _ int) bool {
		w.WriteHeader(503)
		return true
	})
	if replay := afterRestart.post("Ира", "ключ", "самокат-1").offer(t, 200); replay != original {
		t.Fatalf("replayed offer %+v, original %+v", replay, original)
	}
	afterRestart.post("Ира", "ключ", "самокат-2").problem(t, 409, "IDEMPOTENCY_CONFLICT")
	other := f.post("Лена", "ключ", "самокат-1").offer(t, 201)
	if other.ID == original.ID {
		t.Fatal("two users shared an offer")
	}

	f.expire(t, original.ID)
	next := f.post("Ира", "ключ", "самокат-2").offer(t, 201)
	if next.ID == original.ID || !next.Expires.After(expires) {
		t.Fatalf("expired offer was reused: %+v", next)
	}
	if replay := f.post("Ира", "ключ", "самокат-2").offer(t, 200); replay != next {
		t.Fatal("replacement offer changed on replay")
	}
	if replay := f.post("Лена", "ключ", "самокат-1").offer(t, 200); replay != other {
		t.Fatal("replacing one user's offer changed the other user's offer")
	}
}

func TestConcurrentOfferCreation(t *testing.T) {
	db := database(t)
	instances := []*fixture{start(t, db, nil), start(t, db, nil)}
	for _, sameScooter := range []bool{true, false} {
		key := uuid.NewString()
		type result struct {
			scooter string
			reply
		}
		const n = 12
		release, results := make(chan struct{}), make(chan result, n)
		for i := 0; i < n; i++ {
			scooter := "one"
			if !sameScooter && i%2 == 1 {
				scooter = "two"
			}
			go func(f *fixture, scooter string) {
				<-release
				results <- result{scooter, f.post("u", key, scooter)}
			}(instances[i%2], scooter)
		}
		close(release)
		var rows []result
		var winner string
		var created offer
		for i := 0; i < n; i++ {
			r := <-results
			rows = append(rows, r)
			if r.status == 201 {
				if winner != "" {
					t.Fatalf("multiple 201s for key %s", key)
				}
				winner, created = r.scooter, r.offer(t, 201)
			}
		}
		if winner == "" {
			t.Fatalf("no request created an offer: %v", rows)
		}
		for _, r := range rows {
			switch {
			case r.scooter != winner:
				r.problem(t, 409, "IDEMPOTENCY_CONFLICT")
			case r.status != 201:
				if o := r.offer(t, 200); o != created {
					t.Fatalf("concurrent replay %+v, originally %+v", o, created)
				}
			}
		}
		var nrows int
		if err := db.QueryRow(context.Background(), "SELECT count(*) FROM offers WHERE user_id=$1 AND request_key=$2", "u", key).Scan(&nrows); err != nil || nrows != 1 {
			t.Fatalf("saved rows %d (%v)", nrows, err)
		}
	}
}

func TestLockForStart(t *testing.T) {
	f := start(t, database(t), nil)
	o := f.post("owner", "key", "scooter").offer(t, 201)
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
	for _, tc := range []struct{ user, key, body string }{
		{"", "k", body}, {"u", "", body}, {"u", "k", `{}`}, {"u", "k", `{`},
		{"u", "k", `{"scooter_id":10}`}, {"u", "k", body + body},
		{"u\xff", "k", body}, {"u", "k\xff", body}, {"u", "k", "{\"scooter_id\":\"s\xff\"}"},
	} {
		f.raw(tc.user, tc.key, []byte(tc.body)).problem(t, 400, "")
	}
	f.db.Close()
	f.post("u", "k", "s1").problem(t, 503, "")
}

func TestOfferReplacementBoundsDatabaseLockWait(t *testing.T) {
	f := start(t, database(t), nil)
	expired := f.post("owner", "key", "s").offer(t, 201)
	f.expire(t, expired.ID)
	ctx := context.Background()
	tx := transaction(t, f.db)
	if _, err := (offers.Store{}).LockForStart(ctx, tx, expired.ID, "owner"); err != nil {
		t.Fatal(err)
	}
	pending := make(chan reply, 1)
	began := time.Now()
	go func() { pending <- f.post("owner", "key", "s") }()
	select {
	case r := <-pending:
		r.problem(t, 503, "")
		if elapsed := time.Since(began); elapsed < 1500*time.Millisecond || elapsed > 3500*time.Millisecond {
			t.Fatalf("locked replacement took %s, expected the 2 s database deadline", elapsed)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("POST /offers did not return 503 while waiting for the locked row")
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if retried := f.post("owner", "key", "s").offer(t, 201); retried.ID == expired.ID {
		t.Fatal("retry after releasing the lock returned the expired offer")
	}
	f.post("other", "key", "s").offer(t, 201)
}
