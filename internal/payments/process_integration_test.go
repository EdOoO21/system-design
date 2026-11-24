//go:build integration

package payments_test

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	p "github.com/EdOoO21/system-design/internal/payments"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Kill the actual worker while its HTTP reply is held at the proxy, after the bank
// commits. Both processes restart against persistent state; the lease expires naturally.
func TestWorkerAndProviderProcessRestart(t *testing.T) {
	f := setup(t)
	dir := t.TempDir()
	build := exec.Command("go", "build", "-race", "-o", dir+"/", "../../cmd/worker", "../../stubs/cmd/external-stubs")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %s: %v", out, err)
	}
	addr := freeAddr(t)
	workerAddr := freeAddr(t)
	stubEnv := []string{"PAYMENTS_DATABASE_URL=" + schemaURL(t, f.bank, "PAYMENTS_TEST_URL"), "STUBS_ADDR=" + addr}
	provider := startProcess(t, filepath.Join(dir, "external-stubs"), stubEnv)
	ready := func() bool { return httpOK("http://" + addr + "/ready") }
	waitUntil(t, ready)
	delivered, release := make(chan struct{}), make(chan struct{})
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		result, err := http.Post("http://"+addr+r.URL.Path, "application/json", r.Body)
		if err != nil {
			http.Error(w, "upstream unavailable", 502)
			return
		}
		defer result.Body.Close()
		if result.StatusCode == 200 {
			select {
			case <-delivered:
			default:
				close(delivered)
				<-release
			}
		}
		w.WriteHeader(result.StatusCode)
		_, _ = io.Copy(w, result.Body)
	}))
	defer proxy.Close()
	defer closeIfOpen(release)
	workerEnv := []string{"RENTAL_DATABASE_URL=" + schemaURL(t, f.orders, "RENTAL_TEST_URL"), "PAYMENTS_URL=" + proxy.URL, "WORKER_ADDR=" + workerAddr}
	worker := startProcess(t, filepath.Join(dir, "worker"), workerEnv)
	waitUntil(t, func() bool { return httpOK("http://" + workerAddr + "/metrics") })
	id := f.order(t)
	f.enqueue(t, id, p.Settle, 70)
	select {
	case <-delivered:
	case <-time.After(5 * time.Second):
		t.Fatal("no provider reply")
	}
	worker()
	provider()
	close(release)
	f.money(t, 99930, 0)
	scalar(t, f.orders, "PROCESSING", "SELECT state FROM payment_operations")
	startProcess(t, filepath.Join(dir, "external-stubs"), stubEnv)
	waitUntil(t, ready)
	startProcess(t, filepath.Join(dir, "worker"), workerEnv)
	waitUntil(t, func() bool {
		var state string
		err := f.orders.QueryRow(t.Context(), "SELECT payment_status FROM orders WHERE id=$1", id).Scan(&state)
		return err == nil && state == "PAID"
	})
	f.money(t, 99930, 0)
	scalar(t, f.bank, 1, "SELECT count(*) FROM receipts")
	scalar(t, f.orders, 2, "SELECT attempts FROM payment_operations")
}

func TestProviderReadinessRequiresWritePrivileges(t *testing.T) {
	bank := testDB(t, "PAYMENTS_TEST_URL", "../../migrations/payments/001_provider.sql")
	dsn := schemaURL(t, bank, "PAYMENTS_TEST_URL")
	grantee := "CURRENT_USER"
	var superuser bool
	check(t, bank.QueryRow(t.Context(), "SELECT current_setting('is_superuser')::boolean").Scan(&superuser))
	if superuser {
		// A superuser bypasses every ACL. Use a read-only role in this test schema.
		grantee = "pg_read_all_data"
		dsn += "&role=pg_read_all_data"
	}
	execSQL(t, bank, "REVOKE INSERT, UPDATE ON accounts, payment_orders, receipts FROM "+grantee)

	binary := filepath.Join(t.TempDir(), "external-stubs")
	if out, err := exec.Command("go", "build", "-race", "-o", binary, "../../stubs/cmd/external-stubs").CombinedOutput(); err != nil {
		t.Fatalf("build: %s: %v", out, err)
	}
	addr := freeAddr(t)
	startProcess(t, binary, []string{"PAYMENTS_DATABASE_URL=" + dsn, "STUBS_ADDR=" + addr})
	baseURL := "http://" + addr
	waitUntil(t, func() bool { return httpOK(baseURL + "/configs") })
	assertReady := func(want int) {
		t.Helper()
		res, err := http.Get(baseURL + "/ready")
		check(t, err)
		res.Body.Close()
		if res.StatusCode != want {
			t.Fatalf("GET /ready: got %d, want %d", res.StatusCode, want)
		}
	}
	assertReady(http.StatusServiceUnavailable)
	execSQL(t, bank, "GRANT INSERT (user_id,balance), UPDATE (balance,reserved) ON accounts TO "+grantee)
	execSQL(t, bank, "GRANT INSERT (order_id,user_id), UPDATE (reserved,closed) ON payment_orders TO "+grantee)
	assertReady(http.StatusServiceUnavailable)
	execSQL(t, bank, "GRANT INSERT (operation_id,order_id,amount,result) ON receipts TO "+grantee)
	assertReady(http.StatusOK)
	status, code, err := post(baseURL, request(uuid.New(), p.Settle, 10))
	check(t, err)
	if status != http.StatusOK || code != p.OK {
		t.Fatalf("SETTLE with column grants: got %d %q", status, code)
	}
	execSQL(t, bank, "REVOKE UPDATE (closed) ON payment_orders FROM "+grantee)
	assertReady(http.StatusServiceUnavailable)
}

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	check(t, err)
	addr := l.Addr().String()
	check(t, l.Close())
	return addr
}
func schemaURL(t *testing.T, db *pgxpool.Pool, key string) string {
	t.Helper()
	u, err := url.Parse(os.Getenv(key))
	check(t, err)
	q := u.Query()
	var schema string
	check(t, db.QueryRow(t.Context(), "SELECT current_schema").Scan(&schema))
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	return u.String()
}
func httpOK(endpoint string) bool {
	client := http.Client{Timeout: 300 * time.Millisecond}
	resp, err := client.Get(endpoint)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == 200
}
func waitUntil(t *testing.T, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(12 * time.Second)
	for time.Now().Before(deadline) {
		if ready() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("timed out waiting for service")
}
func startProcess(t *testing.T, binary string, env []string) func() {
	t.Helper()
	cmd := exec.Command(binary)
	cmd.Env = append(os.Environ(), env...)
	var log bytes.Buffer
	cmd.Stderr = &log
	cmd.Stdout = &log
	check(t, cmd.Start())
	stop := func() {
		if cmd.ProcessState != nil {
			return
		}
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if t.Failed() {
			t.Logf("%s: %s", filepath.Base(binary), log.String())
		}
	}
	t.Cleanup(stop)
	return stop
}
