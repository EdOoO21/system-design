//go:build integration

package e2e_test

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/EdOoO21/system-design/internal/payments"
	stub "github.com/EdOoO21/system-design/stubs/payments"
	"github.com/google/uuid"
)

func TestRentalTripAtOfferAmountBoundary(t *testing.T) {
	db := database(t)
	applyMigration(t, db, "005_orders.sql")
	applyMigration(t, db, "010_payment_operations.sql")
	upstream := httptest.NewServer(&sources{calls: make(map[string]int), hook: func(w http.ResponseWriter, r *http.Request, _ int) bool {
		id := r.URL.Query().Get("id")
		switch r.URL.Path {
		case scooterPath:
			fmt.Fprintf(w, `{"id":%q,"zone_id":%q,"charge":100}`, id, id)
		case userPath:
			fmt.Fprintf(w, `{"id":%q,"has_subscription":false,"trusted":false}`, id)
		case tariffPath:
			minute, unlock := int64(0), int64(math.MaxInt64)
			if id == "unbillable" {
				minute, unlock = 60, math.MaxInt64-5
			}
			fmt.Fprintf(w, `{"id":%q,"price_per_minute":%d,"price_unlock":%d,"default_deposit":0}`, id, minute, unlock)
		default:
			return false
		}
		return true
	}})
	t.Cleanup(upstream.Close)
	baseURL := startRentalAPI(t, buildRentalAPI(t), db.Config().ConnString(), upstream.URL)
	checkReadiness(t, apiReadiness(baseURL), http.StatusOK, "status", "ready")
	call := func(method, path, body string) reply {
		return callRentalAPI(t, baseURL, method, path, "rider", body)
	}
	call(http.MethodPost, "/offers", `{"scooter_id":"unbillable"}`).problem(t, http.StatusServiceUnavailable, "TARIFF_UNAVAILABLE")
	var offerCount int
	if err := db.QueryRow(t.Context(), "SELECT count(*) FROM offers").Scan(&offerCount); err != nil || offerCount != 0 {
		t.Fatalf("unbillable quote stored %d offers (%v)", offerCount, err)
	}

	start := func() tripReply {
		offer := call(http.MethodPost, "/offers", `{"scooter_id":"limit"}`).offer(t)
		return call(http.MethodPost, "/orders/create", `{"offer_id":"`+offer.ID.String()+`"}`).
			order(t, http.StatusCreated, "ACTIVE", "PENDING")
	}
	started := start()
	if _, err := db.Exec(t.Context(), "UPDATE orders SET started_at=clock_timestamp()-interval '6 seconds' WHERE id=$1", started.ID); err != nil {
		t.Fatal(err)
	}
	path := "/orders/" + started.ID.String()
	view := call(http.MethodGet, path, "").order(t, http.StatusOK, "ACTIVE", "PENDING")
	finish := call(http.MethodPost, path+"/finish", "").order(t, http.StatusOK, "FINISHED", "PENDING")
	if view.Amount != math.MaxInt64 || finish.Amount != view.Amount {
		t.Fatalf("unexpected amounts at int64 boundary: view=%d, finish=%d", view.Amount, finish.Amount)
	}
	var settleAmount int64
	if err := db.QueryRow(t.Context(), "SELECT amount FROM payment_operations WHERE order_id=$1 AND type='SETTLE'", started.ID).
		Scan(&settleAmount); err != nil || settleAmount != finish.Amount {
		t.Fatalf("SETTLE amount %d (%v), want %d", settleAmount, err, finish.Amount)
	}
	start() // The finished order released the scooter.
}

func TestRentalTripFromOfferToSettlement(t *testing.T) {
	db := database(t)
	applyMigration(t, db, "005_orders.sql")
	applyMigration(t, db, "010_payment_operations.sql")
	bank := newDatabase(t, "PAYMENTS_TEST_URL")
	migration, err := os.ReadFile("../../migrations/payments/001_provider.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bank.Exec(t.Context(), string(migration)); err != nil {
		t.Fatal(err)
	}
	providerMux := http.NewServeMux()
	stub.New(bank, 10_000, nil).Register(providerMux)
	provider := httptest.NewServer(providerMux)
	t.Cleanup(provider.Close)
	client, err := payments.NewClient(provider.URL)
	if err != nil {
		t.Fatal(err)
	}
	worker := payments.NewWorker(db, client)
	upstream := httptest.NewServer(&sources{calls: make(map[string]int), hook: func(w http.ResponseWriter, r *http.Request, _ int) bool {
		if r.URL.Path != userPath {
			return false
		}
		fmt.Fprintf(w, `{"id":%q,"has_subscription":false,"trusted":false}`, r.URL.Query().Get("id"))
		return true
	}})
	t.Cleanup(upstream.Close)
	baseURL := startRentalAPI(t, buildRentalAPI(t), db.Config().ConnString(), upstream.URL)
	checkReadiness(t, apiReadiness(baseURL), http.StatusOK, "status", "ready")

	for _, test := range []struct {
		name, rider, afterHold, afterSettle string
		balance                             int64
		providerCode                        string
	}{
		{"paid", "rider\u00a0", "HELD", "PAID", 10_000, payments.OK},
		{"insufficient funds", "debtor", "DEBT", "DEBT", 0, payments.Insufficient},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			if _, err := bank.Exec(ctx, `INSERT INTO accounts(user_id,balance) VALUES ($1,$2)`, test.rider, test.balance); err != nil {
				t.Fatal(err)
			}
			call := func(method, path, body string) reply {
				return callRentalAPI(t, baseURL, method, path, test.rider, body)
			}
			quote := call(http.MethodPost, "/offers", `{"scooter_id":"scooter-1"}`).offer(t)
			startBody := `{"offer_id":"` + quote.ID.String() + `"}`
			callRentalAPI(t, baseURL, http.MethodPost, "/orders/create", "other", startBody).problem(t, http.StatusNotFound, "NOT_FOUND")
			started := call(http.MethodPost, "/orders/create", startBody).order(t, http.StatusCreated, "ACTIVE", "PENDING")
			if started.ID == uuid.Nil || quote.Deposit <= 0 {
				t.Fatalf("unexpected order or offer: %+v %+v", started, quote)
			}
			if retry := call(http.MethodPost, "/orders/create", startBody).order(t, http.StatusOK, "ACTIVE", "PENDING"); retry.ID != started.ID {
				t.Fatalf("start replay returned %v, want %v", retry.ID, started.ID)
			}
			if _, err := db.Exec(ctx, `UPDATE orders SET started_at=clock_timestamp()-interval '125 seconds' WHERE id=$1`, started.ID); err != nil {
				t.Fatal(err)
			}
			if did, err := worker.Step(ctx); err != nil || !did {
				t.Fatalf("process HOLD: %t, %v", did, err)
			}
			path := "/orders/" + started.ID.String()
			active := call(http.MethodGet, path, "").order(t, http.StatusOK, "ACTIVE", test.afterHold)
			active.checkDebt(t)
			if active.Amount < quote.Unlock+125*quote.Minute/60 {
				t.Fatalf("active amount %d does not reflect the offer %+v", active.Amount, quote)
			}
			finished := call(http.MethodPost, path+"/finish", "").order(t, http.StatusOK, "FINISHED", "PENDING")
			if finished.Amount < active.Amount {
				t.Fatalf("finish amount fell from %d to %d", active.Amount, finished.Amount)
			}
			if did, err := worker.Step(ctx); err != nil || !did {
				t.Fatalf("process SETTLE: %t, %v", did, err)
			}
			settled := call(http.MethodGet, path, "").order(t, http.StatusOK, "FINISHED", test.afterSettle)
			settled.checkDebt(t)
			if settled.Amount != finished.Amount {
				t.Fatalf("stored amount %d, want %d", settled.Amount, finished.Amount)
			}
			if replay := call(http.MethodPost, path+"/finish", "").order(t, http.StatusOK, "FINISHED", test.afterSettle); replay.Amount != settled.Amount {
				t.Fatalf("finish replay returned %d, want %d", replay.Amount, settled.Amount)
			}
			var holdAmount, settleAmount int64
			var settleCode string
			if err := bank.QueryRow(ctx, `SELECT h.amount,s.amount,s.result FROM receipts h JOIN receipts s USING (order_id)
				WHERE h.operation_id=$1 AND s.operation_id=$2`, started.ID.String()+":HOLD", started.ID.String()+":SETTLE").
				Scan(&holdAmount, &settleAmount, &settleCode); err != nil {
				t.Fatal(err)
			}
			if holdAmount != quote.Deposit || settleAmount != settled.Amount || settleCode != test.providerCode {
				t.Fatalf("unexpected provider receipts: HOLD %d, SETTLE %d %s", holdAmount, settleAmount, settleCode)
			}
			if test.afterSettle == "DEBT" {
				newOffer := call(http.MethodPost, "/offers", `{"scooter_id":"scooter-1"}`).offer(t)
				call(http.MethodPost, "/orders/create", `{"offer_id":"`+newOffer.ID.String()+`"}`).order(t, http.StatusCreated, "ACTIVE", "PENDING")
			}
		})
	}
}

func callRentalAPI(t *testing.T, baseURL, method, path, user, body string) reply {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, baseURL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-User-Id", user)
	req.Header.Set("X-Request-Id", "rental-e2e")
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 3 * time.Second}
	res, err := client.Do(req)
	result := readReply(res, err)
	if err == nil && res.Header.Get("X-Request-Id") != "rental-e2e" {
		t.Fatal("response lost X-Request-Id")
	}
	return result
}

type tripReply struct {
	ID      uuid.UUID `json:"order_id"`
	Status  string    `json:"status"`
	Payment string    `json:"payment_status"`
	Amount  int64     `json:"amount"`
	Debt    *int64    `json:"debt_amount"`
}

func (r reply) order(t *testing.T, httpStatus int, trip, payment string) tripReply {
	t.Helper()
	r.expect(t, httpStatus)
	var got tripReply
	if err := json.Unmarshal(r.body, &got); err != nil || got.Status != trip || got.Payment != payment {
		t.Fatalf("order response %s (%v), want %s %s", r.body, err, trip, payment)
	}
	return got
}

func (r tripReply) checkDebt(t *testing.T) {
	t.Helper()
	if (r.Payment == "DEBT") != (r.Debt != nil) || r.Debt != nil && *r.Debt != r.Amount {
		t.Fatalf("unexpected debt amount in %+v", r)
	}
}
