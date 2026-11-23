//go:build integration

package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EdOoO21/system-design/internal/offers"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Each integration test owns its schema on the PostgreSQL instance named by RENTAL_TEST_URL.
func database(t *testing.T) *pgxpool.Pool {
	t.Helper()
	db := databaseAt001(t)
	applyMigration(t, db, "002_offers_drop_request_key.sql")
	return db
}

func databaseAt001(t *testing.T) *pgxpool.Pool {
	t.Helper()
	db := newDatabase(t, "RENTAL_TEST_URL")
	applyMigration(t, db, "001_offers.sql")
	return db
}

func newDatabase(t *testing.T, env string) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	dsn := os.Getenv(env)
	if dsn == "" {
		t.Fatalf("integration tests require %s", env)
	}
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	schema := "test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	quoted := pgx.Identifier{schema}.Sanitize()
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+quoted); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(ctx, "DROP SCHEMA "+quoted+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	cfg, err := pgxpool.ParseConfig(withSessionParam(t, dsn, "search_path", schema))
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 4
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	return db
}

// Test-generated parameter names and values are plain PostgreSQL identifiers.
func withSessionParam(t *testing.T, dsn, name, value string) string {
	t.Helper()
	if !strings.HasPrefix(dsn, "postgres://") && !strings.HasPrefix(dsn, "postgresql://") {
		return dsn + " " + name + "=" + value
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal("invalid PostgreSQL URL")
	}
	q := u.Query()
	q.Set(name, value)
	u.RawQuery = q.Encode()
	return u.String()
}

func applyMigration(t *testing.T, db *pgxpool.Pool, name string) {
	t.Helper()
	migration, err := os.ReadFile("../../migrations/rental/" + name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(t.Context(), string(migration)); err != nil {
		t.Fatalf("apply %s: %v", name, err)
	}
}

const (
	scooterPath = "/scooter-data"
	userPath    = "/user-profile"
	tariffPath  = "/tariff-zone-data"
	configPath  = "/configs"
)

type sourceHook func(http.ResponseWriter, *http.Request, int) bool

type sources struct {
	mu    sync.Mutex
	calls map[string]int
	hook  sourceHook
}

func (s *sources) count(path string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[path]
}

func (s *sources) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.calls[r.URL.Path]++
	n := s.calls[r.URL.Path]
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodGet {
		http.Error(w, "method", http.StatusMethodNotAllowed)
		return
	}
	if s.hook != nil && s.hook(w, r, n) {
		return
	}
	id := r.URL.Query().Get("id")
	switch r.URL.Path {
	case configPath:
		fmt.Fprint(w, config("1", 600))
	case scooterPath:
		fmt.Fprintf(w, `{"id":%q,"zone_id":"centre","charge":27}`, id)
	case userPath:
		fmt.Fprintf(w, `{"id":%q,"has_subscription":true,"trusted":true}`, id)
	case tariffPath:
		fmt.Fprintf(w, `{"id":%q,"price_per_minute":100,"price_unlock":300,"default_deposit":900}`, id)
	default:
		http.NotFound(w, r)
	}
}

func config(surge string, ttl int) string {
	return fmt.Sprintf(`{"surge":%q,"low_charge_discount":"1","tariff_cache_ttl_seconds":%d}`, surge, ttl)
}

type fixture struct {
	db      *pgxpool.Pool
	sources *sources
	api     *httptest.Server
}

func start(t *testing.T, db *pgxpool.Pool, hook sourceHook) *fixture {
	t.Helper()
	s := &sources{calls: make(map[string]int), hook: hook}
	upstream := httptest.NewServer(s)
	t.Cleanup(upstream.Close)
	ctx, cancel := context.WithCancel(context.Background())
	svc := offers.New(ctx, db, upstream.URL)
	mux := http.NewServeMux()
	svc.Register(mux)
	mux.HandleFunc("GET /test-metrics", svc.Metrics)
	api := httptest.NewServer(mux)
	t.Cleanup(api.Close)
	t.Cleanup(cancel)
	return &fixture{db, s, api}
}

type reply struct {
	status int
	body   []byte
	err    error
}

func (f *fixture) raw(user string, body []byte, extra http.Header) reply {
	return f.request(context.Background(), user, bytes.NewReader(body), extra)
}

func (f *fixture) request(ctx context.Context, user string, body io.Reader, extra http.Header) reply {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.api.URL+"/offers", body)
	if err != nil {
		return reply{err: err}
	}
	if user != "" {
		req.Header.Set("X-User-Id", user)
	}
	for name, values := range extra {
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}
	req.Header.Set("Content-Type", "application/json")
	return readReply(f.api.Client().Do(req))
}

func readReply(res *http.Response, err error) reply {
	if err != nil {
		return reply{err: err}
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	return reply{res.StatusCode, b, err}
}

func (f *fixture) post(user, scooter string) reply {
	body, err := json.Marshal(map[string]string{"scooter_id": scooter})
	if err != nil {
		return reply{err: err}
	}
	return f.raw(user, body, nil)
}

type offer struct {
	ID       uuid.UUID `json:"offer_id"`
	Minute   int64     `json:"price_per_minute"`
	Unlock   int64     `json:"price_unlock"`
	Deposit  int64     `json:"deposit"`
	Expires  time.Time `json:"expires_at"`
	Fallback bool      `json:"user_fallback"`
}

func (r reply) expect(t *testing.T, status int) {
	t.Helper()
	if r.err != nil || r.status != status {
		t.Fatalf("HTTP %d, body %s, error %v; want %d", r.status, r.body, r.err, status)
	}
}

func (r reply) offer(t *testing.T) offer {
	t.Helper()
	r.expect(t, http.StatusOK)
	var o offer
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(r.body, &o); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(r.body, &fields); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"offer_id", "price_per_minute", "price_unlock", "deposit", "expires_at", "user_fallback"} {
		if fields[k] == nil || string(fields[k]) == "null" {
			t.Fatalf("missing %s in %s", k, r.body)
		}
	}
	_, offset := o.Expires.Zone()
	if o.ID == uuid.Nil || o.Expires.IsZero() || offset != 0 {
		t.Fatalf("invalid offer ID or expiry in %s", r.body)
	}
	return o
}

func (r reply) problem(t *testing.T, status int, code string) {
	t.Helper()
	r.expect(t, status)
	var p struct{ Code, Description string }
	if err := json.Unmarshal(r.body, &p); err != nil || p.Code == "" || p.Description == "" || (code != "" && p.Code != code) {
		t.Fatalf("want JSON error %q and description, got %s (%v)", code, r.body, err)
	}
}

func (f *fixture) expire(t *testing.T, id uuid.UUID) {
	t.Helper()
	tag, err := f.db.Exec(context.Background(), "UPDATE offers SET created_at=created_at-interval '3 minutes', expires_at=expires_at-interval '3 minutes' WHERE id=$1", id)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("expire offer %v: %s (%v)", id, tag, err)
	}
}

func transaction(t *testing.T, db *pgxpool.Pool) pgx.Tx {
	t.Helper()
	ctx := context.Background()
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := tx.Rollback(ctx); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
			t.Error(err)
		}
	})
	return tx
}
