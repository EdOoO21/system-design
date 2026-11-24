package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/EdOoO21/system-design/internal/offers"
	"github.com/EdOoO21/system-design/internal/orders"
	"github.com/EdOoO21/system-design/internal/payments"
	"github.com/EdOoO21/system-design/internal/platform"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

func run(ctx context.Context) error {
	dsn := os.Getenv("RENTAL_DATABASE_URL")
	if dsn == "" {
		return errors.New("RENTAL_DATABASE_URL is required")
	}
	base, err := url.Parse(os.Getenv("SOURCES_URL"))
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" || base.RawQuery != "" || base.Fragment != "" {
		return errors.New("SOURCES_URL must be an HTTP base URL")
	}
	db, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return errors.New("invalid RENTAL_DATABASE_URL")
	}
	defer db.Close()
	svc := offers.New(ctx, db, base.String())
	mux := http.NewServeMux()
	svc.Register(mux)
	orders.NewService(db, offers.Store{}, payments.Queue{}).Register(mux)
	mux.HandleFunc("GET /metrics", svc.Metrics)
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /ready", func(w http.ResponseWriter, r *http.Request) {
		probe, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		var ready bool
		// Check the rental schema and permissions without writing probe rows.
		err := db.QueryRow(probe, `
			SELECT current_setting('transaction_read_only') = 'off'
			   AND NOT EXISTS (
			       SELECT id, user_id, scooter_id, zone_id, price_per_minute, price_unlock,
			              deposit, expires_at, user_fallback FROM offers LIMIT 0
			   )
			   AND NOT EXISTS (
			       SELECT id, offer_id, user_id, scooter_id, price_per_minute, price_unlock,
			              deposit, status, started_at, finished_at, amount, payment_status FROM orders LIMIT 0
			   )
			   AND EXISTS (
			       SELECT 1
			       FROM pg_catalog.pg_index i
			       JOIN pg_catalog.pg_class idx ON idx.oid = i.indexrelid
			       JOIN pg_catalog.pg_attribute key ON key.attrelid = i.indrelid AND key.attnum = i.indkey[0]
			       WHERE i.indrelid = 'orders'::regclass
			         AND idx.relname = 'orders_one_active_per_scooter'
			         AND i.indisunique AND i.indisvalid AND i.indisready AND i.indislive
			         AND i.indnkeyatts = 1 AND key.attname = 'scooter_id'
			         AND pg_catalog.pg_get_expr(i.indpred, i.indrelid) = '(status = ''ACTIVE''::text)'
			   )
			   AND NOT EXISTS (
			       SELECT order_id, type, amount, request_id FROM payment_operations LIMIT 0
			   )
			   AND (
			       -- Enqueue uses ON CONFLICT (order_id, type). PostgreSQL accepts either
			       -- key order and INCLUDE columns, but rejects deferred arbiters.
			       SELECT coalesce(bool_and(i.indimmediate), false)
			       FROM pg_catalog.pg_index i
			       JOIN pg_catalog.pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = i.indkey[0]
			       JOIN pg_catalog.pg_attribute b ON b.attrelid = i.indrelid AND b.attnum = i.indkey[1]
			       WHERE i.indrelid = 'payment_operations'::regclass
			         AND i.indisunique AND i.indisvalid AND i.indpred IS NULL AND i.indnkeyatts = 2
			         AND (a.attname, b.attname) IN (('order_id', 'type'), ('type', 'order_id'))
			   )
			   AND NOT EXISTS (
			       SELECT 1 FROM unnest(ARRAY['user_id', 'scooter_id', 'zone_id',
			           'price_per_minute', 'price_unlock', 'deposit', 'user_fallback',
			           'created_at', 'expires_at']) AS written(col)
			       WHERE NOT has_column_privilege('offers', col, 'INSERT')
			   )
			   AND NOT EXISTS (
			       SELECT 1 FROM pg_catalog.pg_attribute
			       WHERE attrelid = 'offers'::regclass
			         AND attname = 'request_key' AND NOT attisdropped
			   )
			   AND has_any_column_privilege('offers', 'UPDATE')
			   AND NOT EXISTS (
			       SELECT 1 FROM (VALUES ('orders', 'SELECT'), ('orders', 'INSERT'), ('orders', 'UPDATE'),
			                             ('payment_operations', 'SELECT'), ('payment_operations', 'INSERT'))
			                   AS needed(rel, perm)
			       WHERE has_table_privilege(to_regclass(rel), perm) IS DISTINCT FROM true
			   )`).Scan(&ready)
		if err != nil || !ready {
			reply(w, http.StatusServiceUnavailable, map[string]string{"code": "DATABASE_UNAVAILABLE", "description": "rental database unavailable"})
			return
		}
		reply(w, http.StatusOK, map[string]string{"status": "ready"})
	})
	for path, allow := range map[string]string{"/offers": "POST", "/health": "GET, HEAD", "/ready": "GET, HEAD", "/metrics": "GET, HEAD"} {
		mux.HandleFunc(path, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Allow", allow)
			reply(w, http.StatusMethodNotAllowed, map[string]string{"code": "METHOD_NOT_ALLOWED", "description": "method not allowed"})
		})
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, http.StatusNotFound, map[string]string{"code": "NOT_FOUND", "description": "unknown route"})
	})
	addr := os.Getenv("API_ADDR")
	if addr == "" {
		addr = ":8080"
	}
	return platform.Serve(ctx, addr, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("X-Request-Id")
		if id == "" || len(id) > 128 {
			id = uuid.NewString()
		}
		r.Header.Set("X-Request-Id", id)
		w.Header().Set("X-Request-Id", id)
		start := time.Now()
		response := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		mux.ServeHTTP(response, r)
		if strings.HasPrefix(r.Pattern, "GET /orders/") || strings.HasPrefix(r.Pattern, "POST /orders/") {
			svc.ObserveHTTP(r.Pattern, response.status, time.Since(start))
		}
	}))
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func reply(w http.ResponseWriter, status int, body map[string]string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		slog.Error("api stopped", "error", err)
		os.Exit(1)
	}
}
