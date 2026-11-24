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

	binary := filepath.Join(t.TempDir(), "api")
	buildCtx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	build := exec.CommandContext(buildCtx, "go", "build", "-o", binary, "./cmd/api")
	build.Dir = "../.."
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build cmd/api: %v\n%s", err, output)
	}
	dsn := db.Config().ConnString()
	ready := startAPIReadinessProbe(t, binary, dsn, upstream.URL)
	checkReadiness(t, ready(), http.StatusServiceUnavailable, "code", "DATABASE_UNAVAILABLE")
	applyMigration(t, db, "002_offers_drop_request_key.sql")
	checkReadiness(t, ready(), http.StatusOK, "status", "ready")

	t.Run("read only connections", func(t *testing.T) {
		readOnlyDSN := withSessionParam(t, dsn, "default_transaction_read_only", "on")
		ready := startAPIReadinessProbe(t, binary, readOnlyDSN, upstream.URL)
		checkReadiness(t, ready(), http.StatusServiceUnavailable, "code", "DATABASE_UNAVAILABLE")
	})
}

func checkReadiness(t *testing.T, r reply, status int, field, want string) {
	t.Helper()
	r.expect(t, status)
	var body map[string]any
	if json.Unmarshal(r.body, &body) != nil || body[field] != want {
		t.Fatalf("expected %s=%q, got %s", field, want, r.body)
	}
}

func startAPIReadinessProbe(t *testing.T, binary, dsn, sourcesURL string) func() reply {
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

	client := &http.Client{Timeout: time.Second}
	return func() reply {
		until := time.Now().Add(5 * time.Second)
		for {
			r := readReply(client.Get("http://" + addr + "/ready"))
			if r.err == nil || time.Now().After(until) {
				return r
			}
			time.Sleep(25 * time.Millisecond)
		}
	}
}
