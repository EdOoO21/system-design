package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/EdOoO21/system-design/internal/payments"
	"github.com/EdOoO21/system-design/internal/platform"
	"github.com/jackc/pgx/v5/pgxpool"
)

func run(parent context.Context) error {
	dsn := os.Getenv("RENTAL_DATABASE_URL")
	if dsn == "" {
		return errors.New("RENTAL_DATABASE_URL is required")
	}
	client, err := payments.NewClient(os.Getenv("PAYMENTS_URL"))
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	db, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return err
	}
	defer db.Close()
	if err = db.Ping(ctx); err != nil {
		return err
	}
	worker := payments.NewWorker(db, client)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() { worker.Run(ctx) })
	}
	wg.Go(func() {
		timer := time.NewTicker(5 * time.Second)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				if _, err := payments.SweepOffers(ctx, db); err != nil && ctx.Err() == nil {
					slog.Error("offer cleanup", "error", err)
				}
			}
		}
	})
	addr := os.Getenv("WORKER_ADDR")
	if addr == "" {
		addr = ":9090"
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /metrics", payments.Metrics(db))
	err = platform.Serve(ctx, addr, mux)
	cancel()
	wg.Wait()
	return err
}

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		slog.Error("worker stopped", "error", err)
		os.Exit(1)
	}
}
