package orders_test

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/EdOoO21/system-design/internal/offers"
	"github.com/EdOoO21/system-design/internal/orders"
	"github.com/EdOoO21/system-design/internal/payments"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestOrderRequestsWithUnavailableDatabase(t *testing.T) {
	cfg, err := pgxpool.ParseConfig("postgres://localhost/rental?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.DialFunc = func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("database down")
	}
	db, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mux := http.NewServeMux()
	orders.NewService(db, offers.Store{}, payments.Queue{}).Register(mux)
	const id = "eb16f553-d3de-43c7-9d15-f57d9150cc5d"
	requests := []struct {
		method, path, body, user, code string
		status                         int
	}{
		{"GET", "/orders/" + id, "", "", "BAD_REQUEST", 400},
		{"GET", "/orders/bad-id", "", "rider", "BAD_REQUEST", 400},
		{"POST", "/orders/create", `{`, "rider", "BAD_REQUEST", 400},
		{"POST", "/orders/create", `{}`, "rider", "BAD_REQUEST", 400},
		{"POST", "/orders/create", `{"offer_id":"` + id + `"} {}`, "rider", "BAD_REQUEST", 400},
		{"POST", "/orders/create", `{"offer_id":"` + id + `"}`, "rider", "DATABASE_UNAVAILABLE", 503},
		{"GET", "/orders/" + id, "", "rider", "DATABASE_UNAVAILABLE", 503},
		{"POST", "/orders/" + id + "/finish", "", "rider", "DATABASE_UNAVAILABLE", 503},
	}
	for _, tt := range requests {
		req := httptest.NewRequestWithContext(t.Context(), tt.method, tt.path, strings.NewReader(tt.body))
		req.Header.Set("X-User-Id", tt.user)
		recorder := httptest.NewRecorder()
		mux.ServeHTTP(recorder, req)
		if recorder.Code != tt.status || !strings.Contains(recorder.Body.String(), `"code":"`+tt.code+`"`) {
			t.Errorf("%s %s: want %d %s, got %d %s", tt.method, tt.path, tt.status, tt.code, recorder.Code, recorder.Body)
		}
	}
}
