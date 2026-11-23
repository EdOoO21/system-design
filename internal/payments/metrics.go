package payments

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func Metrics(db *pgxpool.Pool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var depth, debts, unknown, lockWaiters int64
		var age float64
		// A full pool must not block the scrape. Once connected, use the scrape's deadline.
		acquireCtx, cancel := context.WithTimeout(r.Context(), time.Second)
		conn, err := db.Acquire(acquireCtx)
		cancel()
		if err == nil {
			err = conn.QueryRow(r.Context(), `SELECT count(*),
            coalesce(extract(epoch FROM statement_timestamp()-min(created_at)),0),
            count(*) FILTER (WHERE outcome_unknown),
            (SELECT count(*) FROM orders WHERE payment_status='DEBT'),
            (SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock')
            FROM payment_operations WHERE state IN ('PENDING','PROCESSING')`).Scan(&depth, &age, &unknown, &debts, &lockWaiters)
			conn.Release()
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		fmt.Fprintln(w, "# HELP rental_worker_db_pool_wait_seconds_total Cumulative seconds spent waiting for successful acquisitions from an empty worker pool.")
		fmt.Fprintln(w, "# TYPE rental_worker_db_pool_wait_seconds_total counter")
		fmt.Fprintf(w, "rental_worker_db_pool_wait_seconds_total %g\n", db.Stat().EmptyAcquireWaitTime().Seconds())
		fmt.Fprintln(w, "# TYPE rental_payment_queue_metrics_available gauge")
		if err != nil {
			fmt.Fprintln(w, "rental_payment_queue_metrics_available 0")
			return
		}
		fmt.Fprintln(w, "rental_payment_queue_metrics_available 1")
		fmt.Fprintf(w, "# TYPE rental_payment_queue_depth gauge\nrental_payment_queue_depth %d\n", depth)
		fmt.Fprintf(w, "# TYPE rental_payment_queue_oldest_seconds gauge\nrental_payment_queue_oldest_seconds %.3f\n", max(0, age))
		fmt.Fprintf(w, "# TYPE rental_payment_debts gauge\nrental_payment_debts %d\n", debts)
		fmt.Fprintf(w, "# TYPE rental_payment_unknown gauge\nrental_payment_unknown %d\n", unknown)
		fmt.Fprintf(w, "# TYPE rental_db_lock_waiters gauge\nrental_db_lock_waiters %d\n", lockWaiters)
	}
}
