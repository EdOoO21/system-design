//go:build integration

package orders_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/EdOoO21/system-design/internal/offers"
	"github.com/EdOoO21/system-design/internal/orders"
	"github.com/EdOoO21/system-design/internal/payments"
	stub "github.com/EdOoO21/system-design/stubs/payments"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func testDB(t *testing.T, env string, files ...string) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv(env)
	if dsn == "" {
		t.Fatalf("%s missing: run scripts/test-payments.sh", env)
	}
	admin, err := pgxpool.New(t.Context(), dsn)
	check(t, err)
	t.Cleanup(admin.Close)
	schema := "orders_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	execSQL(t, admin, "CREATE SCHEMA "+schema)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	cfg, err := pgxpool.ParseConfig(dsn)
	check(t, err)
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	cfg.ConnConfig.RuntimeParams["timezone"] = "Europe/Moscow"
	cfg.MaxConns = 8
	db, err := pgxpool.NewWithConfig(t.Context(), cfg)
	check(t, err)
	t.Cleanup(db.Close)
	for _, file := range files {
		sql, err := os.ReadFile(file)
		check(t, err)
		execSQL(t, db, string(sql))
	}
	return db
}

func execSQL(t *testing.T, db *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	_, err := db.Exec(t.Context(), sql, args...)
	check(t, err)
}

func assertSQL[T comparable](t *testing.T, db *pgxpool.Pool, want T, sql string, args ...any) {
	t.Helper()
	var got T
	check(t, db.QueryRow(t.Context(), sql, args...).Scan(&got))
	if got != want {
		t.Fatalf("%s: got %v, want %v", sql, got, want)
	}
}

type fixture struct {
	db  *pgxpool.Pool
	api *http.ServeMux
}

func setup(t *testing.T) fixture {
	t.Helper()
	db := testDB(t, "RENTAL_TEST_URL", "../../migrations/rental/001_offers.sql",
		"../../migrations/rental/002_offers_drop_request_key.sql", "../../migrations/rental/005_orders.sql",
		"../../migrations/rental/010_payment_operations.sql")
	mux := http.NewServeMux()
	orders.NewService(db, offers.Store{}, payments.Queue{}).Register(mux)
	return fixture{db, mux}
}

func (f fixture) offer(t *testing.T, scooter string, ttl string) (id uuid.UUID, expiresAt time.Time) {
	t.Helper()
	id = uuid.New()
	err := f.db.QueryRow(t.Context(), `INSERT INTO offers
		(id,user_id,scooter_id,zone_id,price_per_minute,price_unlock,deposit,user_fallback,expires_at)
		VALUES ($1,'rider',$2,'centre',1800,4500,5000,false,clock_timestamp()+$3::text::interval) RETURNING expires_at`,
		id, scooter, ttl).Scan(&expiresAt)
	check(t, err)
	return id, expiresAt
}

type reply struct {
	Code          string    `json:"code"`
	OrderID       uuid.UUID `json:"order_id"`
	Status        string    `json:"status"`
	PaymentStatus string    `json:"payment_status"`
	StartedAt     time.Time `json:"started_at"`
	FinishedAt    time.Time `json:"finished_at"`
	CalculatedAt  time.Time `json:"calculated_at"`
	Amount        int64     `json:"amount"`
	DebtAmount    *int64    `json:"debt_amount"`
}

func request(ctx context.Context, method, path, user, body string) *http.Request {
	req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
	req.Header.Set("X-User-Id", user)
	req.Header.Set("X-Request-Id", "orders-test")
	return req
}

func startRequest(ctx context.Context, id uuid.UUID, user string) *http.Request {
	return request(ctx, "POST", "/orders/create", user, `{"offer_id":"`+id.String()+`"}`)
}

func (f fixture) send(req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	f.api.ServeHTTP(rec, req)
	return rec
}

func expect(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) reply {
	t.Helper()
	var result reply
	if rec.Code != status || rec.Header().Get("X-Request-Id") != "orders-test" {
		t.Fatalf("wanted %d, got %d with headers %v and body %s", status, rec.Code, rec.Header(), rec.Body)
	}
	check(t, json.Unmarshal(rec.Body.Bytes(), &result))
	if result.Code != code {
		t.Fatalf("wanted code %q, got %q", code, result.Code)
	}
	return result
}

func (f fixture) start(t *testing.T, scooter string) reply {
	t.Helper()
	id, _ := f.offer(t, scooter, "2 minutes")
	return expect(t, f.send(startRequest(t.Context(), id, "rider")), 201, "")
}

func (f fixture) parallel(left, right *http.Request) (*httptest.ResponseRecorder, *httptest.ResponseRecorder) {
	start := make(chan struct{})
	leftDone := make(chan *httptest.ResponseRecorder, 1)
	rightDone := make(chan *httptest.ResponseRecorder, 1)
	go func() { <-start; leftDone <- f.send(left) }()
	go func() { <-start; rightDone <- f.send(right) }()
	close(start)
	return <-leftDone, <-rightDone
}

func TestConcurrentStartAndOwnership(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	id, _ := f.offer(t, "scooter", "2 minutes")
	expect(t, f.send(startRequest(ctx, id, "other")), 404, "NOT_FOUND")
	first, second := f.parallel(startRequest(ctx, id, "rider"), startRequest(ctx, id, "rider"))
	if first.Code == 200 {
		first, second = second, first
	}
	created := expect(t, first, 201, "")
	replay := expect(t, second, 200, "")
	if created.OrderID == uuid.Nil || created.Status != "ACTIVE" || created.PaymentStatus != "PENDING" ||
		created.StartedAt.Location() != time.UTC || created != replay {
		t.Fatalf("unexpected start and replay: %+v %+v", created, replay)
	}
	path := "/orders/" + created.OrderID.String()
	expect(t, f.send(request(ctx, "GET", path, "other", "")), 404, "NOT_FOUND")
	expect(t, f.send(request(ctx, "POST", path+"/finish", "other", "")), 404, "NOT_FOUND")
	assertSQL(t, f.db, int64(1), "SELECT count(*) FROM orders")
	assertSQL(t, f.db, int64(5000), "SELECT amount FROM payment_operations WHERE order_id=$1 AND type='HOLD'", created.OrderID)
	assertSQL(t, f.db, "orders-test", "SELECT request_id FROM payment_operations WHERE order_id=$1", created.OrderID)

	other, _ := f.offer(t, "scooter", "2 minutes")
	expect(t, f.send(startRequest(ctx, other, "rider")), 409, "SCOOTER_BUSY")
	expired, _ := f.offer(t, "another-scooter", "-1 second")
	expect(t, f.send(startRequest(ctx, expired, "rider")), 409, "OFFER_EXPIRED")
	execSQL(t, f.db, "UPDATE offers SET expires_at=clock_timestamp() WHERE id=$1", id)
	_, err := payments.SweepOffers(ctx, f.db)
	check(t, err)
	assertSQL(t, f.db, int64(0), "SELECT count(*) FROM offers WHERE id=$1", id)
	if again := expect(t, f.send(startRequest(ctx, id, "rider")), 200, ""); again != created {
		t.Fatalf("start replay after offer removal: %+v", again)
	}
	expect(t, f.send(startRequest(ctx, id, "other")), 404, "NOT_FOUND")
}

func TestDifferentOffersCompeteForScooter(t *testing.T) {
	f := setup(t)
	one, _ := f.offer(t, "scooter", "2 minutes")
	two, _ := f.offer(t, "scooter", "2 minutes")
	first, second := f.parallel(startRequest(t.Context(), one, "rider"), startRequest(t.Context(), two, "rider"))
	if first.Code == 409 {
		first, second = second, first
	}
	expect(t, first, 201, "")
	expect(t, second, 409, "SCOOTER_BUSY")
	assertSQL(t, f.db, int64(1), "SELECT count(*) FROM orders WHERE status='ACTIVE'")
	assertSQL(t, f.db, int64(1), "SELECT count(*) FROM payment_operations")
}

func TestConcurrentFinishAndFreeCancellation(t *testing.T) {
	f := setup(t)
	started := f.start(t, "scooter")
	path := "/orders/" + started.OrderID.String()
	ctx := t.Context()
	// Simulate a clock that moved backwards after the order started.
	var storedStart time.Time
	check(t, f.db.QueryRow(ctx, "UPDATE orders SET started_at=clock_timestamp()+interval '1 minute' WHERE id=$1 RETURNING started_at",
		started.OrderID).Scan(&storedStart))
	first, second := f.parallel(request(ctx, "POST", path+"/finish", "rider", ""), request(ctx, "POST", path+"/finish", "rider", ""))
	finished := expect(t, first, 200, "")
	if again := expect(t, second, 200, ""); finished != again || finished.OrderID != started.OrderID ||
		finished.Status != "CANCELLED" || finished.Amount != 0 || finished.PaymentStatus != "PENDING" ||
		!finished.FinishedAt.Equal(storedStart) || finished.FinishedAt.Location() != time.UTC {
		t.Fatalf("unexpected finish and replay: %+v %+v", finished, again)
	}
	assertSQL(t, f.db, true, "SELECT finished_at = started_at FROM orders WHERE id=$1", started.OrderID)
	assertSQL(t, f.db, int64(0), "SELECT amount FROM payment_operations WHERE order_id=$1 AND type='SETTLE'", started.OrderID)
	assertSQL(t, f.db, int64(2), "SELECT count(*) FROM payment_operations WHERE order_id=$1", started.OrderID)
	f.start(t, "scooter")
}

type droppedReply http.Header

func (r droppedReply) Header() http.Header     { return http.Header(r) }
func (droppedReply) WriteHeader(int)           {}
func (droppedReply) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestReplayAfterLostResponse(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	// Lose the response after the order or its finish is committed.
	id, _ := f.offer(t, "scooter", "2 minutes")
	f.api.ServeHTTP(make(droppedReply), startRequest(ctx, id, "rider"))
	started := expect(t, f.send(startRequest(ctx, id, "rider")), 200, "")
	path := "/orders/" + started.OrderID.String() + "/finish"
	f.api.ServeHTTP(make(droppedReply), request(ctx, "POST", path, "rider", ""))
	var committedAt time.Time
	check(t, f.db.QueryRow(ctx, "SELECT finished_at FROM orders WHERE id=$1", started.OrderID).Scan(&committedAt))
	finished := expect(t, f.send(request(ctx, "POST", path, "rider", "")), 200, "")
	if !finished.FinishedAt.Equal(committedAt) {
		t.Fatalf("finish time changed on replay: %v vs %v", finished.FinishedAt, committedAt)
	}
	assertSQL(t, f.db, int64(1), "SELECT count(*) FROM orders")
	assertSQL(t, f.db, int64(2), "SELECT count(*) FROM payment_operations")
}

func TestStartRechecksOfferAfterWaitingForScooter(t *testing.T) {
	f := setup(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	current := f.start(t, "scooter")
	tx, err := f.db.Begin(ctx)
	check(t, err)
	defer tx.Rollback(context.Background())
	_, err = tx.Exec(ctx, "UPDATE orders SET status='FINISHED', finished_at=clock_timestamp(),amount=4500 WHERE id=$1", current.OrderID)
	check(t, err)
	id, expiresAt := f.offer(t, "scooter", "3 seconds")
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- f.send(startRequest(ctx, id, "rider")) }()
	waitForBlockedRequest(t, ctx, f.db, tx, done)
	_, err = f.db.Exec(ctx, "SELECT pg_sleep(GREATEST(0, EXTRACT(EPOCH FROM ($1::timestamptz-clock_timestamp())) + 0.01)::float8)", expiresAt)
	check(t, err)
	check(t, tx.Commit(ctx))
	expect(t, <-done, 409, "OFFER_EXPIRED")
	assertSQL(t, f.db, int64(1), "SELECT count(*) FROM orders")
	assertSQL(t, f.db, int64(1), "SELECT count(*) FROM payment_operations")
}

func TestFinishReadsTimeAfterWaitingForOrder(t *testing.T) {
	f := setup(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	started := f.start(t, "scooter")
	tx, err := f.db.Begin(ctx)
	check(t, err)
	defer tx.Rollback(context.Background())
	_, err = tx.Exec(ctx, "SELECT id FROM orders WHERE id=$1 FOR UPDATE", started.OrderID)
	check(t, err)
	finishPath := "/orders/" + started.OrderID.String() + "/finish"
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- f.send(request(ctx, "POST", finishPath, "rider", "")) }()
	waitForBlockedRequest(t, ctx, f.db, tx, done)
	var beforeRelease time.Time
	check(t, tx.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&beforeRelease))
	check(t, tx.Commit(ctx))
	finished := expect(t, <-done, 200, "")
	if finished.FinishedAt.Before(beforeRelease) {
		t.Fatalf("finish used time before the lock was released: %v < %v", finished.FinishedAt, beforeRelease)
	}
}

func TestFinishTimeoutRollsBackAndCanBeRetried(t *testing.T) {
	f := setup(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	started := f.start(t, "scooter")
	tx, err := f.db.Begin(ctx)
	check(t, err)
	defer tx.Rollback(context.Background())
	_, err = tx.Exec(ctx, "SELECT id FROM orders WHERE id=$1 FOR UPDATE", started.OrderID)
	check(t, err)
	path := "/orders/" + started.OrderID.String() + "/finish"
	expect(t, f.send(request(ctx, "POST", path, "rider", "")), 503, "DATABASE_UNAVAILABLE")
	check(t, tx.Commit(ctx))

	assertSQL(t, f.db, "ACTIVE", "SELECT status FROM orders WHERE id=$1", started.OrderID)
	assertSQL(t, f.db, int64(0), "SELECT count(*) FROM payment_operations WHERE order_id=$1 AND type='SETTLE'", started.OrderID)
	finished := expect(t, f.send(request(ctx, "POST", path, "rider", "")), 200, "")
	replay := expect(t, f.send(request(ctx, "POST", path, "rider", "")), 200, "")
	if finished != replay {
		t.Fatalf("finish changed on replay: %+v %+v", finished, replay)
	}
	assertSQL(t, f.db, int64(1), "SELECT count(*) FROM payment_operations WHERE order_id=$1 AND type='SETTLE'", started.OrderID)
}

func waitForBlockedRequest(t *testing.T, ctx context.Context, db *pgxpool.Pool, blocker pgx.Tx, done <-chan *httptest.ResponseRecorder) {
	t.Helper()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var blocked bool
		check(t, db.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_stat_activity WHERE $1::bigint = ANY(pg_blocking_pids(pid)))`,
			int64(blocker.Conn().PgConn().PID())).Scan(&blocked))
		if blocked {
			return
		}
		select {
		case <-ticker.C:
		case rec := <-done:
			t.Fatalf("request completed before lock wait: %d %s", rec.Code, rec.Body)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}

func TestOrderAndPaymentOperationRollbackTogether(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	id, _ := f.offer(t, "scooter", "2 minutes")
	execSQL(t, f.db, "ALTER TABLE payment_operations ADD CONSTRAINT reject_hold CHECK (type <> 'HOLD')")
	expect(t, f.send(startRequest(ctx, id, "rider")), 500, "INTERNAL_ERROR")
	assertSQL(t, f.db, int64(0), "SELECT count(*) FROM orders")
	execSQL(t, f.db, "ALTER TABLE payment_operations DROP CONSTRAINT reject_hold")
	started := expect(t, f.send(startRequest(ctx, id, "rider")), 201, "")
	path := "/orders/" + started.OrderID.String() + "/finish"
	execSQL(t, f.db, "ALTER TABLE payment_operations ADD CONSTRAINT reject_settle CHECK (type <> 'SETTLE')")
	expect(t, f.send(request(ctx, "POST", path, "rider", "")), 500, "INTERNAL_ERROR")
	assertSQL(t, f.db, "ACTIVE", "SELECT status FROM orders WHERE id=$1", started.OrderID)
	assertSQL(t, f.db, int64(1), "SELECT count(*) FROM payment_operations")
	execSQL(t, f.db, "ALTER TABLE payment_operations DROP CONSTRAINT reject_settle")
	expect(t, f.send(request(ctx, "POST", path, "rider", "")), 200, "")
}

func TestOrderViewAndPaymentWorker(t *testing.T) {
	f := setup(t)
	bank := testDB(t, "PAYMENTS_TEST_URL", "../../migrations/payments/001_provider.sql")
	mux := http.NewServeMux()
	stub.New(bank, 100_000, nil).Register(mux)
	provider := httptest.NewServer(mux)
	t.Cleanup(provider.Close)
	client, err := payments.NewClient(provider.URL)
	check(t, err)
	worker := payments.NewWorker(f.db, client)
	ctx := t.Context()
	started := f.start(t, "scooter")
	path := "/orders/" + started.OrderID.String()
	execSQL(t, f.db, "UPDATE orders SET started_at=clock_timestamp()-interval '125 seconds', payment_status='DEBT' WHERE id=$1", started.OrderID)
	view := expect(t, f.send(request(ctx, "GET", path, "rider", "")), 200, "")
	seconds := int64(view.CalculatedAt.Sub(view.StartedAt) / time.Second)
	if view.Status != "ACTIVE" || !view.FinishedAt.IsZero() || view.CalculatedAt.Location() != time.UTC ||
		view.Amount != 4500+30*seconds || view.DebtAmount == nil || *view.DebtAmount != view.Amount || view.PaymentStatus != "DEBT" {
		t.Fatalf("unexpected active view: %+v", view)
	}
	did, err := worker.Step(ctx)
	check(t, err)
	if !did {
		t.Fatal("worker had no HOLD to process")
	}
	beforeFinish := expect(t, f.send(request(ctx, "GET", path, "rider", "")), 200, "")
	if beforeFinish.PaymentStatus != "HELD" || beforeFinish.DebtAmount != nil {
		t.Fatalf("unexpected state after HOLD: %+v", beforeFinish)
	}
	finished := expect(t, f.send(request(ctx, "POST", path+"/finish", "rider", "")), 200, "")
	seconds = int64(finished.FinishedAt.Sub(view.StartedAt) / time.Second)
	if finished.Amount != 4500+30*seconds || finished.Status != "FINISHED" || finished.PaymentStatus != "PENDING" {
		t.Fatalf("unexpected finish: %+v", finished)
	}
	assertSQL(t, f.db, finished.Amount, "SELECT amount FROM payment_operations WHERE order_id=$1 AND type='SETTLE'", started.OrderID)
	did, err = worker.Step(ctx)
	check(t, err)
	if !did {
		t.Fatal("worker had no SETTLE to process")
	}
	paid := expect(t, f.send(request(ctx, "GET", path, "rider", "")), 200, "")
	if paid.PaymentStatus != "PAID" || paid.DebtAmount != nil || paid.Amount != finished.Amount ||
		!paid.FinishedAt.Equal(finished.FinishedAt) || !paid.CalculatedAt.Equal(finished.FinishedAt) {
		t.Fatalf("unexpected completed view: %+v", paid)
	}
	again := expect(t, f.send(request(ctx, "POST", path+"/finish", "rider", "")), 200, "")
	if again.PaymentStatus != "PAID" || again.Amount != finished.Amount || !again.FinishedAt.Equal(finished.FinishedAt) {
		t.Fatalf("unexpected repeat after payment: %+v", again)
	}
}
