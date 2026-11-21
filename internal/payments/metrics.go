package payments

import (
	"fmt"
	"net/http"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Derive gauges from durable state so a restart or a second worker cannot reset them.
func Metrics(db *pgxpool.Pool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var depth, debts, unknown int64
		var age float64
		err := db.QueryRow(r.Context(), `SELECT count(*),
            coalesce(extract(epoch FROM statement_timestamp()-min(created_at)),0),
            count(*) FILTER (WHERE outcome_unknown),
            (SELECT count(*) FROM orders WHERE payment_status='DEBT')
            FROM payment_operations WHERE state IN ('PENDING','PROCESSING')`).Scan(&depth, &age, &unknown, &debts)
		if err != nil {
			http.Error(w, "metrics unavailable", 503)
			return
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		fmt.Fprintf(w, "# TYPE rental_payment_queue_depth gauge\nrental_payment_queue_depth %d\n", depth)
		fmt.Fprintf(w, "# TYPE rental_payment_queue_oldest_seconds gauge\nrental_payment_queue_oldest_seconds %.3f\n", max(0, age))
		fmt.Fprintf(w, "# TYPE rental_payment_debts gauge\nrental_payment_debts %d\n", debts)
		fmt.Fprintf(w, "# TYPE rental_payment_unknown gauge\nrental_payment_unknown %d\n", unknown)
	}
}
