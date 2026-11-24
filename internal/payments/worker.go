package payments

import (
	"context"
	"log/slog"
	"math/rand/v2"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func transition(j job, r delivery) (state, pay string, unknown bool) {
	switch r.kind {
	case approved:
		if j.Type == Hold {
			return "SUCCEEDED", "HELD", false
		}
		return "SUCCEEDED", "PAID", false
	case declined:
		return "DECLINED", "DEBT", false
	}
	if j.Type == Hold {
		return "PENDING", "DEBT", false
	}
	unknown = j.unknown || r.kind == uncertain
	if unknown || j.Amount == 0 {
		return "PENDING", "PENDING", unknown
	}
	return "PENDING", "DEBT", false
}

func retryDelay(attempt int) time.Duration {
	capDelay := min(time.Second<<min(max(attempt-1, 0), 6), time.Minute)
	return capDelay/2 + time.Duration(rand.Int64N(int64(capDelay/2)+1))
}

type Worker struct {
	store  store
	client *Client
	lease  time.Duration
}

func NewWorker(db *pgxpool.Pool, c *Client) *Worker { return &Worker{store{db}, c, 5 * time.Second} }

// Step processes at most one operation; false means there was no due work.
func (w *Worker) Step(ctx context.Context) (bool, error) {
	j, err := w.store.claim(ctx, w.lease)
	if err != nil || j == nil {
		return false, err
	}
	if j.skipped {
		return true, nil
	}
	r := w.client.send(ctx, j.Request, j.trace)
	err = w.store.finish(ctx, j, r, retryDelay(j.attempts))
	slog.InfoContext(ctx, "payment attempt", "order_id", j.OrderID, "operation_id", j.OperationID, "request_id", j.trace, "attempt", j.attempts, "result", r.code, "write_error", err)
	return true, err
}

func (w *Worker) Run(ctx context.Context) {
	for ctx.Err() == nil {
		did, err := w.Step(ctx)
		if err != nil && ctx.Err() == nil {
			slog.ErrorContext(ctx, "payment queue", "err", err)
		}
		if !did || err != nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
}
