package sources

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/EdOoO21/system-design/internal/payments"
	paymentstub "github.com/EdOoO21/system-design/stubs/payments"
)

func call(t *testing.T, mux *http.ServeMux, method, path, body string, status int) {
	t.Helper()
	resp := httptest.NewRecorder()
	mux.ServeHTTP(resp, httptest.NewRequest(method, path, strings.NewReader(body)))
	if resp.Code != status {
		t.Fatalf("%s %s: got %d (%s), want %d", method, path, resp.Code, resp.Body, status)
	}
}

func TestFaultsApplyOnlyToTheSelectedSource(t *testing.T) {
	mux := http.NewServeMux()
	NewFaults().Register(mux)
	call(t, mux, "POST", "/admin/faults", `{"source":"scooters","error_rate":1}`, 200)
	call(t, mux, "GET", "/scooter-data?id=s1", "", 503)
	call(t, mux, "GET", "/user-profile?id=u1", "", 200)
	call(t, mux, "GET", "/tariff-zone-data?id=z1", "", 200)
	call(t, mux, "GET", "/configs", "", 200)
	call(t, mux, "POST", "/admin/faults", `{"source":"scooters","error_rate":2}`, 400)
	call(t, mux, "GET", "/scooter-data?id=s1", "", 503)
	call(t, mux, "POST", "/admin/faults", `{"source":"scooters"}`, 200)
	call(t, mux, "GET", "/scooter-data?id=s1", "", 200)
}

func TestPaymentFaultAppliesToTheSelectedOperation(t *testing.T) {
	mux := http.NewServeMux()
	faults := NewFaults()
	faults.Register(mux)
	call(t, mux, "POST", "/admin/faults", `{"source":"payments","error_rate":1,"mode":"lose_reply_after_commit","operation":"SETTLE"}`, 200)
	if got := faults.Payment(t.Context(), payments.Request{Type: payments.Settle}); got != paymentstub.LoseReplyAfterCommit {
		t.Fatalf("SETTLE got %v", got)
	}
	if got := faults.Payment(t.Context(), payments.Request{Type: payments.Hold}); got != paymentstub.NoFault {
		t.Fatalf("HOLD got %v", got)
	}
	call(t, mux, "POST", "/admin/faults", `{"source":"payments","delay_ms":10000,"error_rate":1}`, 200)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got := faults.Payment(ctx, payments.Request{Type: payments.Settle}); got != paymentstub.NoFault {
		t.Fatalf("canceled payment got %v", got)
	}
}
