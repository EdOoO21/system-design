package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/jackc/pgx/v5"
)

type loadOrder struct {
	ID, UserID, Status, PaymentStatus, SettleState string
	Amount, SettleAmount                           int64
}

type receipt struct {
	OrderID, UserID, Result   string
	Amount, Balance, Reserved int64
	Closed                    bool
}

func iterationCount(path string) (int, error) {
	file, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer file.Close()
	var result struct {
		Metrics struct {
			Iterations struct {
				Count int `json:"count"`
			} `json:"iterations"`
		} `json:"metrics"`
	}
	if err := json.NewDecoder(file).Decode(&result); err != nil {
		return 0, err
	}
	if result.Metrics.Iterations.Count <= 0 {
		return 0, fmt.Errorf("k6 summary has no completed iterations")
	}
	return result.Metrics.Iterations.Count, nil
}

// Match this run exactly, including when another run ID begins with the same prefix.
const runFilter = `left(o.user_id, char_length($1)) = $1
	AND substring(o.user_id from char_length($1) + 1) ~ '^[0-9]+$'`

func completedOrders(ctx context.Context, rental *pgx.Conn, prefix string, want int) (map[string]loadOrder, error) {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	for {
		rows, err := rental.Query(ctx, `
			SELECT o.id::text, o.user_id, o.status, o.payment_status, coalesce(s.state, ''),
				coalesce(o.amount, -1), coalesce(s.amount, -1)
			FROM orders o LEFT JOIN payment_operations s ON s.order_id = o.id AND s.type = 'SETTLE'
			WHERE `+runFilter, prefix)
		if err != nil {
			return nil, err
		}
		orders, err := pgx.CollectRows(rows, pgx.RowToStructByPos[loadOrder])
		if err != nil {
			return nil, err
		}
		if len(orders) != want {
			return nil, fmt.Errorf("k6 completed %d iterations, found %d orders for %s", want, len(orders), prefix)
		}

		paid := make(map[string]loadOrder, want)
		users := make(map[string]bool, want)
		for _, order := range orders {
			if users[order.UserID] || order.Status != "FINISHED" || order.Amount <= 0 || order.SettleAmount != order.Amount {
				return nil, fmt.Errorf("unexpected order or SETTLE amount: %+v", order)
			}
			users[order.UserID] = true
			switch {
			case order.PaymentStatus == "PAID" && order.SettleState == "SUCCEEDED":
				paid[order.ID] = order
			case order.SettleState == "PENDING" || order.SettleState == "PROCESSING":
				// The worker may still be draining the queue after the last finish.
			default:
				return nil, fmt.Errorf("order %s ended with payment %s and SETTLE %s",
					order.ID, order.PaymentStatus, order.SettleState)
			}
		}
		if len(paid) == want {
			return paid, nil
		}

		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("%d of %d orders still waiting for SETTLE: %w", want-len(paid), want, ctx.Err())
		case <-ticker.C:
		}
	}
}

func verifyReceipts(ctx context.Context, bank *pgx.Conn, prefix string, orders map[string]loadOrder) error {
	rows, err := bank.Query(ctx, `
		SELECT o.order_id::text, o.user_id, r.result, r.amount, a.balance,
			a.reserved + o.reserved, o.closed
		FROM payment_orders o JOIN accounts a ON a.user_id = o.user_id
		JOIN receipts r ON r.order_id = o.order_id AND r.operation_id = o.order_id::text || ':SETTLE'
		WHERE `+runFilter, prefix)
	if err != nil {
		return err
	}
	receipts, err := pgx.CollectRows(rows, pgx.RowToStructByPos[receipt])
	if err != nil {
		return err
	}
	if len(receipts) != len(orders) {
		return fmt.Errorf("found %d SETTLE receipts for %d paid orders", len(receipts), len(orders))
	}
	for _, receipt := range receipts {
		order, ok := orders[receipt.OrderID]
		// Each load iteration gets a new demo account funded with 100000 kopecks.
		if !ok || receipt.UserID != order.UserID || receipt.Result != "OK" || receipt.Amount != order.Amount ||
			!receipt.Closed || receipt.Reserved != 0 || receipt.Balance != 100_000-order.Amount {
			return fmt.Errorf("receipt or balance does not match order %s", receipt.OrderID)
		}
	}
	return nil
}

func run() error {
	if len(os.Args) != 3 || os.Args[1] == "" {
		return fmt.Errorf("usage: load-audit RUN_ID K6_SUMMARY")
	}
	want, err := iterationCount(os.Args[2])
	if err != nil {
		return err
	}
	timeout := 30 * time.Second
	if raw := os.Getenv("LOAD_AUDIT_TIMEOUT"); raw != "" {
		timeout, err = time.ParseDuration(raw)
		if err != nil || timeout <= 0 {
			return fmt.Errorf("invalid LOAD_AUDIT_TIMEOUT %q", raw)
		}
	}
	rentalURL, bankURL := os.Getenv("RENTAL_DATABASE_URL"), os.Getenv("PAYMENTS_DATABASE_URL")
	if rentalURL == "" || bankURL == "" {
		return fmt.Errorf("RENTAL_DATABASE_URL and PAYMENTS_DATABASE_URL are required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	rental, err := pgx.Connect(ctx, rentalURL)
	if err != nil {
		return err
	}
	defer rental.Close(context.Background())
	bank, err := pgx.Connect(ctx, bankURL)
	if err != nil {
		return err
	}
	defer bank.Close(context.Background())

	prefix := "load-" + os.Args[1] + "-"
	orders, err := completedOrders(ctx, rental, prefix, want)
	if err != nil {
		return err
	}
	if err := verifyReceipts(ctx, bank, prefix, orders); err != nil {
		return err
	}
	fmt.Printf("%s: verified %d paid orders, SETTLE receipts and balances\n", os.Args[1], want)
	return nil
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
