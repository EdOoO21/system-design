package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/EdOoO21/system-design/internal/platform"
	paymentstub "github.com/EdOoO21/system-design/stubs/payments"
	"github.com/EdOoO21/system-design/stubs/sources"
	"github.com/jackc/pgx/v5/pgxpool"
)

func run(ctx context.Context) error {
	dsn := os.Getenv("PAYMENTS_DATABASE_URL")
	if dsn == "" {
		return errors.New("PAYMENTS_DATABASE_URL is required")
	}
	db, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return err
	}
	defer db.Close()
	mux := http.NewServeMux()
	faults := sources.NewFaults()
	faults.Register(mux)
	paymentstub.NewWithFaults(db, 100_000, faults.Payment).Register(mux)
	mux.HandleFunc("GET /ready", func(w http.ResponseWriter, r *http.Request) {
		probe, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		var ready bool
		err := db.QueryRow(probe, `
			SELECT current_setting('transaction_read_only') = 'off'
				AND NOT EXISTS (SELECT user_id, balance, reserved FROM accounts LIMIT 0)
				AND NOT EXISTS (SELECT order_id, user_id, reserved, closed FROM payment_orders LIMIT 0)
				AND NOT EXISTS (SELECT operation_id, order_id, amount, result FROM receipts LIMIT 0)
				AND NOT EXISTS (
				    SELECT 1 FROM (VALUES
				        ('accounts',       'INSERT', ARRAY['user_id', 'balance']),
				        ('accounts',       'UPDATE', ARRAY['balance', 'reserved']),
				        ('payment_orders', 'INSERT', ARRAY['order_id', 'user_id']),
				        ('payment_orders', 'UPDATE', ARRAY['reserved', 'closed']),
				        ('receipts',       'INSERT', ARRAY['operation_id', 'order_id', 'amount', 'result'])
				    ) AS writes(rel, privilege, cols)
				    CROSS JOIN LATERAL unnest(writes.cols) AS required(col)
				    WHERE NOT has_column_privilege(writes.rel, required.col, writes.privilege)
				)
		`).Scan(&ready)
		if err != nil || !ready {
			http.Error(w, "payments unavailable", 503)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	addr := os.Getenv("STUBS_ADDR")
	if addr == "" {
		addr = ":8081"
	}
	return platform.Serve(ctx, addr, mux)
}

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		slog.Error("external-stubs stopped", "error", err)
		os.Exit(1)
	}
}
