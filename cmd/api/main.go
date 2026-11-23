package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	"github.com/EdOoO21/system-design/internal/orders"
	"github.com/EdOoO21/system-design/internal/payments"
	"github.com/EdOoO21/system-design/internal/platform"
	"github.com/jackc/pgx/v5/pgxpool"
)

func run(ctx context.Context) error {
	dsn := os.Getenv("RENTAL_DATABASE_URL")
	if dsn == "" {
		return errors.New("RENTAL_DATABASE_URL is required")
	}
	db, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return err
	}
	defer db.Close()

	mux := http.NewServeMux()
	orders.NewService(db, orders.PostgresOfferStore{}, payments.Queue{}).Register(mux)
	addr := os.Getenv("API_ADDR")
	if addr == "" {
		addr = ":8080"
	}
	return platform.Serve(ctx, addr, mux)
}

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		slog.Error("rental API stopped", "error", err)
		os.Exit(1)
	}
}
