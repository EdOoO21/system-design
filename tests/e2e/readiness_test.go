//go:build integration

package e2e_test

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestAPIReadinessAcrossMigration(t *testing.T) {
	db := databaseAt001(t)
	upstream := httptest.NewServer(&sources{calls: make(map[string]int)})
	t.Cleanup(upstream.Close)

	binary := buildRentalAPI(t)
	dsn := db.Config().ConnString()
	baseURL := startRentalAPI(t, binary, dsn, upstream.URL)
	ready := func() reply { return apiReadiness(baseURL) }
	checkReadiness(t, ready(), http.StatusServiceUnavailable, "code", "DATABASE_UNAVAILABLE")
	applyMigration(t, db, "002_offers_drop_request_key.sql")
	checkReadiness(t, ready(), http.StatusServiceUnavailable, "code", "DATABASE_UNAVAILABLE")
	applyMigration(t, db, "005_orders.sql")
	checkReadiness(t, ready(), http.StatusServiceUnavailable, "code", "DATABASE_UNAVAILABLE")
	applyMigration(t, db, "010_payment_operations.sql")
	checkReadiness(t, ready(), http.StatusOK, "status", "ready")

	if _, err := db.Exec(t.Context(), "ALTER TABLE orders RENAME COLUMN started_at TO old_started_at"); err != nil {
		t.Fatal(err)
	}
	checkReadiness(t, ready(), http.StatusServiceUnavailable, "code", "DATABASE_UNAVAILABLE")
	if _, err := db.Exec(t.Context(), "ALTER TABLE orders RENAME COLUMN old_started_at TO started_at"); err != nil {
		t.Fatal(err)
	}
	checkReadiness(t, ready(), http.StatusOK, "status", "ready")

	t.Run("active scooter index", func(t *testing.T) {
		for _, ddl := range []string{
			"DROP INDEX orders_one_active_per_scooter",
			"CREATE INDEX orders_one_active_per_scooter ON orders (scooter_id) WHERE status = 'ACTIVE'",
			"DROP INDEX orders_one_active_per_scooter; CREATE UNIQUE INDEX orders_one_active_per_scooter ON orders (scooter_id) WHERE status = 'FINISHED'",
		} {
			if _, err := db.Exec(t.Context(), ddl); err != nil {
				t.Fatal(err)
			}
			checkReadiness(t, ready(), http.StatusServiceUnavailable, "code", "DATABASE_UNAVAILABLE")
		}
		if _, err := db.Exec(t.Context(), `DROP INDEX orders_one_active_per_scooter;
			CREATE UNIQUE INDEX orders_one_active_per_scooter ON orders (scooter_id) WHERE status = 'ACTIVE'`); err != nil {
			t.Fatal(err)
		}
		checkReadiness(t, ready(), http.StatusOK, "status", "ready")
	})

	t.Run("queue conflict key", func(t *testing.T) {
		for _, step := range []struct {
			ddl    string
			status int
		}{
			{"ALTER TABLE payment_operations DROP CONSTRAINT payment_operations_order_id_type_key", http.StatusServiceUnavailable},
			{"CREATE UNIQUE INDEX partial_key ON payment_operations (order_id, type) WHERE amount > 0", http.StatusServiceUnavailable},
			{"ALTER TABLE payment_operations ADD CONSTRAINT delayed_key UNIQUE (order_id, type) DEFERRABLE", http.StatusServiceUnavailable},
			{"ALTER TABLE payment_operations DROP CONSTRAINT delayed_key", http.StatusServiceUnavailable},
			{"CREATE UNIQUE INDEX queue_key ON payment_operations (type, order_id) INCLUDE (amount)", http.StatusOK},
		} {
			if _, err := db.Exec(t.Context(), step.ddl); err != nil {
				t.Fatal(err)
			}
			ready().expect(t, step.status)
		}
	})

	t.Run("read only connections", func(t *testing.T) {
		readOnlyDSN := withSessionParam(t, dsn, "default_transaction_read_only", "on")
		baseURL := startRentalAPI(t, binary, readOnlyDSN, upstream.URL)
		checkReadiness(t, apiReadiness(baseURL), http.StatusServiceUnavailable, "code", "DATABASE_UNAVAILABLE")
	})
}

func buildRentalAPI(t *testing.T) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "api")
	buildCtx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	build := exec.CommandContext(buildCtx, "go", "build", "-o", binary, "./cmd/api")
	build.Dir = "../.."
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build cmd/api: %v\n%s", err, output)
	}
	return binary
}

func checkReadiness(t *testing.T, r reply, status int, field, want string) {
	t.Helper()
	r.expect(t, status)
	var body map[string]any
	if json.Unmarshal(r.body, &body) != nil || body[field] != want {
		t.Fatalf("expected %s=%q, got %s", field, want, r.body)
	}
}

func startRentalAPI(t *testing.T, binary, dsn, sourcesURL string) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), binary)
	cmd.Env = append(os.Environ(), "API_ADDR="+addr, "SOURCES_URL="+sourcesURL, "RENTAL_DATABASE_URL="+dsn)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// testing cancels t.Context before running cleanups.
	t.Cleanup(func() { _ = cmd.Wait() })
	return "http://" + addr
}

func apiReadiness(baseURL string) reply {
	client := &http.Client{Timeout: time.Second}
	until := time.Now().Add(5 * time.Second)
	for {
		r := readReply(client.Get(baseURL + "/ready"))
		if r.err == nil || time.Now().After(until) {
			return r
		}
		time.Sleep(25 * time.Millisecond)
	}
}
