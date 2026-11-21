//go:build integration

package payments_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	p "github.com/EdOoO21/system-design/internal/payments"
	stub "github.com/EdOoO21/system-design/stubs/payments"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type fixture struct {
	orders, bank *pgxpool.Pool
	worker       *p.Worker
	server       *httptest.Server
}

func testDB(t *testing.T, env string, files ...string) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv(env)
	if dsn == "" {
		t.Fatalf("%s missing: run scripts/test-payments.sh", env)
	}
	ctx := t.Context()
	admin, err := pgxpool.New(ctx, dsn)
	check(t, err)
	schema := "test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	execSQL(t, admin, "CREATE SCHEMA "+schema)
	t.Cleanup(func() {
		defer admin.Close()
		_, err := admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		if err != nil {
			t.Error(err)
		}
	})
	cfg, err := pgxpool.ParseConfig(dsn)
	check(t, err)
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	check(t, err)
	t.Cleanup(db.Close)
	for _, file := range files {
		sql, err := os.ReadFile(file)
		check(t, err)
		execSQL(t, db, string(sql))
	}
	return db
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func execSQL(t *testing.T, db *pgxpool.Pool, q string, args ...any) {
	t.Helper()
	_, err := db.Exec(t.Context(), q, args...)
	check(t, err)
}

func scalar[T comparable](t *testing.T, db *pgxpool.Pool, want T, q string, args ...any) {
	t.Helper()
	var got T
	check(t, db.QueryRow(t.Context(), q, args...).Scan(&got))
	if got != want {
		t.Fatalf("%s: got %v, want %v", q, got, want)
	}
}

func setup(t *testing.T) *fixture {
	t.Helper()
	return &fixture{orders: testDB(t, "RENTAL_TEST_URL", "testdata/orders_offers.sql", "../../migrations/rental/010_payment_operations.sql"),
		bank: testDB(t, "PAYMENTS_TEST_URL", "../../migrations/payments/001_provider.sql")}
}

func (f *fixture) serve(t *testing.T, fault func(p.Request) stub.Fault) {
	mux := http.NewServeMux()
	stub.New(f.bank, 1000, fault).Register(mux)
	f.server = httptest.NewServer(mux)
	t.Cleanup(f.server.Close)
	f.connect(t, f.server.URL)
}

func (f *fixture) connect(t *testing.T, url string) {
	c, err := p.NewClient(url)
	check(t, err)
	f.worker = p.NewWorker(f.orders, c)
}

func (f *fixture) order(t *testing.T) uuid.UUID {
	id := uuid.New()
	execSQL(t, f.orders, "INSERT INTO orders(id,user_id,status) VALUES($1,'rider','ACTIVE')", id)
	return id
}

func (f *fixture) enqueue(t *testing.T, id uuid.UUID, op p.OpType, amount int64) {
	t.Helper()
	ctx := p.WithRequestID(t.Context(), "test-request")
	check(t, pgx.BeginFunc(ctx, f.orders, func(tx pgx.Tx) error {
		if op == p.Settle {
			if _, err := tx.Exec(ctx, "UPDATE orders SET status='FINISHED',payment_status='PENDING' WHERE id=$1", id); err != nil {
				return err
			}
		}
		return (p.Queue{}).Enqueue(ctx, tx, id, op, amount)
	}))
}

func (f *fixture) step(t *testing.T) {
	t.Helper()
	did, err := f.worker.Step(t.Context())
	check(t, err)
	if !did {
		t.Fatal("expected a ready operation")
	}
}

func (f *fixture) retry(t *testing.T) {
	execSQL(t, f.orders, "UPDATE payment_operations SET next_attempt_at=clock_timestamp() WHERE state='PENDING'")
}

func (f *fixture) expire(t *testing.T) {
	execSQL(t, f.orders, "UPDATE payment_operations SET lease_until=clock_timestamp()-interval '1 second' WHERE state='PROCESSING'")
}

func (f *fixture) status(t *testing.T, id uuid.UUID, want string) {
	t.Helper()
	scalar(t, f.orders, want, "SELECT payment_status FROM orders WHERE id=$1", id)
}

func (f *fixture) money(t *testing.T, balance, held int64) {
	t.Helper()
	scalar(t, f.bank, balance, "SELECT balance FROM accounts WHERE user_id='rider'")
	scalar(t, f.bank, held, "SELECT reserved FROM accounts WHERE user_id='rider'")
}

func (f *fixture) metric(t *testing.T, line string) {
	res := httptest.NewRecorder()
	p.Metrics(f.orders)(res, httptest.NewRequest("GET", "/metrics", nil))
	if res.Code != 200 || !strings.Contains(res.Body.String(), line+"\n") {
		t.Fatalf("missing %q: %s", line, res.Body.String())
	}
}

func TestQueueTransactionAndRepeat(t *testing.T) {
	f := setup(t)
	id := f.order(t)
	ctx := t.Context()
	tx, err := f.orders.Begin(ctx)
	check(t, err)
	q := p.Queue{}
	check(t, q.Enqueue(ctx, tx, id, p.Hold, 200))
	scalar(t, f.orders, 0, "SELECT count(*) FROM payment_operations")
	check(t, tx.Rollback(ctx))
	scalar(t, f.orders, 0, "SELECT count(*) FROM payment_operations")
	f.enqueue(t, id, p.Hold, 200)
	tx, err = f.orders.Begin(ctx)
	check(t, err)
	defer tx.Rollback(ctx)
	check(t, q.Enqueue(ctx, tx, id, p.Hold, 200))
	if err := q.Enqueue(ctx, tx, id, p.Hold, 201); err != p.ErrAmountConflict {
		t.Fatalf("conflict: %v", err)
	}
	scalar(t, f.orders, 1, "SELECT count(*) FROM payment_operations WHERE amount=200")
}

func TestTripAndLostResponse(t *testing.T) {
	f := setup(t)
	id := f.order(t)
	var mode atomic.Uint32
	f.serve(t, func(p.Request) stub.Fault { return stub.Fault(mode.Load()) })
	f.enqueue(t, id, p.Hold, 400)
	f.step(t)
	f.status(t, id, "HELD")
	f.money(t, 1000, 400)
	f.enqueue(t, id, p.Settle, 250)
	mode.Store(uint32(stub.LoseReplyAfterCommit))
	f.step(t)
	f.status(t, id, "PENDING")
	f.money(t, 750, 0)
	f.metric(t, "rental_payment_unknown 1")
	f.server.Close() // restart the HTTP provider over the same persistent database
	f.serve(t, func(p.Request) stub.Fault { return stub.BeforeExecution })
	f.retry(t)
	f.step(t)
	f.status(t, id, "PENDING")
	f.metric(t, "rental_payment_unknown 1")
	f.server.Close()
	f.serve(t, nil)
	f.retry(t)
	f.step(t)
	f.status(t, id, "PAID")
	f.money(t, 750, 0)
	f.metric(t, "rental_payment_queue_depth 0")
	f.metric(t, "rental_payment_unknown 0")
	scalar(t, f.bank, 2, "SELECT count(*) FROM receipts")
}

func TestUndeliveredAndSkippedHold(t *testing.T) {
	f := setup(t)
	id := f.order(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	check(t, err)
	url := "http://" + listener.Addr().String()
	check(t, listener.Close())
	f.connect(t, url)
	f.enqueue(t, id, p.Hold, 200)
	f.step(t)
	f.status(t, id, "DEBT")
	f.metric(t, "rental_payment_debts 1")
	f.retry(t)
	f.enqueue(t, id, p.Settle, 25)
	f.step(t)
	scalar(t, f.orders, "SKIPPED", "SELECT state FROM payment_operations WHERE type='HOLD'")
	f.step(t)
	f.status(t, id, "DEBT")
	f.serve(t, nil)
	f.retry(t)
	f.step(t)
	f.status(t, id, "PAID")
	f.money(t, 975, 0)
}

func TestCrashBeforeHTTP(t *testing.T) {
	f := setup(t)
	id := f.order(t)
	f.serve(t, nil)
	f.enqueue(t, id, p.Settle, 90)
	got, err := f.worker.ClaimWithoutSendingForTest(t.Context())
	check(t, err)
	if !got {
		t.Fatal("no claim")
	}
	scalar(t, f.bank, 0, "SELECT count(*) FROM receipts")
	f.connect(t, f.server.URL)
	did, err := f.worker.Step(t.Context())
	check(t, err)
	if did {
		t.Fatal("live lease taken twice")
	}
	f.expire(t)
	f.step(t)
	f.status(t, id, "PAID")
	f.money(t, 910, 0)
	scalar(t, f.orders, 2, "SELECT attempts FROM payment_operations")
}

// The first handler commits at the bank and withholds its reply until a second worker
// has reclaimed the expired lease. A stale timeout must not roll back PAID.
func TestLostWorkerAfterHTTPAndLateResult(t *testing.T) {
	f := setup(t)
	id := f.order(t)
	var calls atomic.Int32
	committed, release := make(chan struct{}), make(chan struct{})
	mux := http.NewServeMux()
	stub.New(f.bank, 1000, nil).Register(mux)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, r)
			close(committed)
			<-release
			panic(http.ErrAbortHandler)
		}
		mux.ServeHTTP(w, r)
	}))
	defer srv.Close()
	defer closeIfOpen(release)
	f.connect(t, srv.URL)
	first := f.worker
	f.enqueue(t, id, p.Settle, 75)
	end := make(chan error, 1)
	go func() { _, err := first.Step(t.Context()); end <- err }()
	select {
	case <-committed:
	case <-time.After(5 * time.Second):
		t.Fatal("provider did not commit")
	}
	f.money(t, 925, 0)
	f.expire(t)
	// The restarted worker cannot know whether the earlier delivery completed.
	f.serve(t, func(p.Request) stub.Fault { return stub.BeforeExecution })
	f.step(t)
	f.status(t, id, "PENDING")
	f.connect(t, srv.URL)
	f.retry(t)
	f.step(t)
	f.status(t, id, "PAID")
	close(release)
	check(t, <-end)
	f.status(t, id, "PAID")
	f.money(t, 925, 0)
	scalar(t, f.orders, "SUCCEEDED", "SELECT state FROM payment_operations")
	scalar(t, f.bank, 1, "SELECT count(*) FROM receipts")
}

func closeIfOpen(ch chan struct{}) {
	select {
	case <-ch:
	default:
		close(ch)
	}
}

func post(url string, req p.Request) (int, string, error) {
	data, err := json.Marshal(req)
	if err != nil {
		return 0, "", err
	}
	res, err := http.Post(url+"/payments/operations", "application/json", bytes.NewReader(data))
	if err != nil {
		return 0, "", err
	}
	defer res.Body.Close()
	var v p.Reply
	err = json.NewDecoder(res.Body).Decode(&v)
	return res.StatusCode, v.Code, err
}

func request(id uuid.UUID, op p.OpType, amount int64) p.Request {
	r := p.Request{OrderID: id, UserID: "rider", Type: op, Amount: amount}
	r.OperationID = r.Key()
	return r
}

func TestProviderReservesAndReplay(t *testing.T) {
	f := setup(t)
	f.serve(t, nil)
	a, b := uuid.New(), uuid.New()
	send := func(r p.Request, status int, code string) {
		t.Helper()
		got, s, err := post(f.server.URL, r)
		check(t, err)
		if got != status || s != code {
			t.Fatalf("got %d %q", got, s)
		}
	}
	send(request(a, p.Hold, 700), 200, p.OK)
	send(request(b, p.Settle, 400), 200, p.Insufficient)
	f.money(t, 1000, 700)
	send(request(a, p.Settle, 0), 200, p.OK)
	f.money(t, 1000, 0)
	send(request(b, p.Settle, 400), 200, p.Insufficient)
	send(request(b, p.Hold, 100), 200, p.Closed)
	send(request(a, p.Settle, 1), 409, "IDEMPOTENCY_CONFLICT")
	c := uuid.New()
	send(request(c, p.Hold, 500), 200, p.OK)
	send(request(c, p.Settle, 1001), 200, p.Insufficient)
	f.money(t, 1000, 0)
	// Concurrent duplicate deliveries spend once, including across provider instances.
	mux := http.NewServeMux()
	stub.New(f.bank, 1000, nil).Register(mux)
	other := httptest.NewServer(mux)
	defer other.Close()
	r := request(uuid.New(), p.Settle, 900)
	var wg sync.WaitGroup
	errs := make(chan error, 12)
	for i := range 12 {
		wg.Go(func() {
			url := f.server.URL
			if i%2 == 1 {
				url = other.URL
			}
			status, code, err := post(url, r)
			if err != nil || status != 200 || code != p.OK {
				errs <- fmt.Errorf("%d %s %v", status, code, err)
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	f.money(t, 100, 0)
}

func TestProviderRequiresExplicitAmount(t *testing.T) {
	f := setup(t)
	f.serve(t, nil)
	id := uuid.New()
	status, code, err := post(f.server.URL, request(id, p.Hold, 200))
	check(t, err)
	if status != http.StatusOK || code != p.OK {
		t.Fatalf("HOLD: %d %s", status, code)
	}
	settle := request(id, p.Settle, 70)
	for _, amountField := range []string{"", `,"amount":null`} {
		body := fmt.Sprintf(`{"operation_id":%q,"order_id":%q,"user_id":"rider","type":"SETTLE"%s}`,
			settle.OperationID, id.String(), amountField)
		res, err := http.Post(f.server.URL+"/payments/operations", "application/json", strings.NewReader(body))
		check(t, err)
		var reply p.Reply
		err = json.NewDecoder(res.Body).Decode(&reply)
		res.Body.Close()
		check(t, err)
		if res.StatusCode != http.StatusBadRequest || reply.Code != "INVALID_REQUEST" {
			t.Fatalf("amount field %q: %d %s", amountField, res.StatusCode, reply.Code)
		}
	}
	f.money(t, 1000, 200)
	scalar(t, f.bank, 0, "SELECT count(*) FROM receipts WHERE operation_id=$1", settle.OperationID)
	status, code, err = post(f.server.URL, settle)
	check(t, err)
	if status != http.StatusOK || code != p.OK {
		t.Fatalf("corrected SETTLE: %d %s", status, code)
	}
	f.money(t, 930, 0)
}

func TestMetricsWhenPoolIsFull(t *testing.T) {
	f := setup(t)
	cfg := f.orders.Config()
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	check(t, err)
	defer pool.Close()
	held, err := pool.Acquire(t.Context())
	check(t, err)
	defer held.Release()

	// Bound the scrape even if the queue query cannot acquire a connection.
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	res := httptest.NewRecorder()
	p.Metrics(pool)(res, httptest.NewRequestWithContext(ctx, http.MethodGet, "/metrics", nil))
	stats := pool.Stat()
	if stats.EmptyAcquireWaitTime() <= 0 {
		t.Fatal("opening the first connection should record a pool wait")
	}
	waitMetric := fmt.Sprintf("rental_worker_db_pool_wait_seconds_total %g\n", stats.EmptyAcquireWaitTime().Seconds())
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), waitMetric) ||
		!strings.Contains(res.Body.String(), "rental_payment_queue_metrics_available 0\n") ||
		strings.Contains(res.Body.String(), "rental_payment_queue_depth ") {
		t.Fatalf("metrics with a saturated pool: %d %s", res.Code, res.Body.String())
	}
	held.Release()
	res = httptest.NewRecorder()
	p.Metrics(pool)(res, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), "rental_payment_queue_metrics_available 1\n") ||
		!strings.Contains(res.Body.String(), "rental_payment_queue_depth 0\n") {
		t.Fatalf("metrics after releasing the connection: %d %s", res.Code, res.Body.String())
	}
}

func TestFinalDeclineAndFreeCancellation(t *testing.T) {
	f := setup(t)
	f.serve(t, nil)
	id := f.order(t)
	f.enqueue(t, id, p.Settle, 1100)
	f.step(t)
	f.status(t, id, "DEBT")
	scalar(t, f.orders, "DECLINED", "SELECT state FROM payment_operations")
	did, err := f.worker.Step(t.Context())
	check(t, err)
	if did {
		t.Fatal("replayed terminal decline")
	}
	id = f.order(t)
	f.enqueue(t, id, p.Hold, 50)
	f.step(t)
	f.enqueue(t, id, p.Settle, 0)
	f.serve(t, func(p.Request) stub.Fault { return stub.BeforeExecution })
	f.step(t)
	f.status(t, id, "PENDING")
	f.serve(t, nil)
	f.retry(t)
	f.step(t)
	f.status(t, id, "PAID")
	f.money(t, 1000, 0)
}

func TestOfferSweep(t *testing.T) {
	f := setup(t)
	execSQL(t, f.orders, `INSERT INTO offers SELECT gen_random_uuid(),clock_timestamp()-interval '1 second' FROM generate_series(1,501)`)
	execSQL(t, f.orders, `INSERT INTO offers VALUES(gen_random_uuid(),clock_timestamp()+interval '1 hour')`)
	for _, want := range []int64{500, 1, 0} {
		n, err := p.SweepOffers(t.Context(), f.orders)
		check(t, err)
		if n != want {
			t.Fatalf("removed %d, want %d", n, want)
		}
	}
	scalar(t, f.orders, 1, "SELECT count(*) FROM offers")
}

func TestDelayedHoldAfterSettlement(t *testing.T) {
	f := setup(t)
	id := f.order(t)
	arrived, release := make(chan struct{}), make(chan struct{})
	f.serve(t, func(r p.Request) stub.Fault {
		if r.Type == p.Hold {
			close(arrived)
			<-release
		}
		return stub.NoFault
	})
	defer closeIfOpen(release)
	f.enqueue(t, id, p.Hold, 100)
	done := make(chan error, 1)
	go func() { _, err := f.worker.Step(t.Context()); done <- err }()
	select {
	case <-arrived:
	case <-time.After(5 * time.Second):
		t.Fatal("HOLD did not reach provider")
	}
	f.enqueue(t, id, p.Settle, 40)
	f.step(t)
	f.status(t, id, "PAID")
	close(release)
	check(t, <-done)
	f.money(t, 960, 0)
	f.status(t, id, "PAID")
	scalar(t, f.orders, "DECLINED", "SELECT state FROM payment_operations WHERE type='HOLD'")
}
