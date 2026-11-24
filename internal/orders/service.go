package orders

import (
	"context"
	"errors"
	"time"

	"github.com/EdOoO21/system-design/internal/offers"
	"github.com/EdOoO21/system-design/internal/payments"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	errNotFound     = errors.New("offer or order not found")
	errOfferExpired = errors.New("offer expired")
	errScooterBusy  = errors.New("scooter is already in use")
)

type Service struct {
	db     *pgxpool.Pool
	offers offers.OfferStore
	queue  payments.PaymentQueue
}

func NewService(db *pgxpool.Pool, store offers.OfferStore, queue payments.PaymentQueue) *Service {
	return &Service{db: db, offers: store, queue: queue}
}

type startResult struct {
	OrderID       uuid.UUID `json:"order_id"`
	Status        string    `json:"status"`
	StartedAt     time.Time `json:"started_at"`
	PaymentStatus string    `json:"payment_status"`
}

type viewResult struct {
	Status        string     `json:"status"`
	StartedAt     time.Time  `json:"started_at"`
	FinishedAt    *time.Time `json:"finished_at"`
	Amount        int64      `json:"amount"`
	CalculatedAt  time.Time  `json:"calculated_at"`
	PaymentStatus string     `json:"payment_status"`
	DebtAmount    *int64     `json:"debt_amount,omitempty"`
}

type finishResult struct {
	OrderID       uuid.UUID `json:"order_id"`
	Status        string    `json:"status"`
	FinishedAt    time.Time `json:"finished_at"`
	Amount        int64     `json:"amount"`
	PaymentStatus string    `json:"payment_status"`
}

func (s *Service) start(ctx context.Context, userID string, offerID uuid.UUID) (result startResult, created bool, err error) {
	err = pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		offer, offerErr := s.offers.LockForStart(ctx, tx, offerID, userID)
		if offerErr != nil && !errors.Is(offerErr, pgx.ErrNoRows) {
			return offerErr
		}

		// This statement takes a fresh snapshot after any wait for the offer.
		err := tx.QueryRow(ctx, `SELECT id, status, started_at, payment_status
			FROM orders WHERE offer_id = $1 AND user_id = $2`, offerID, userID).
			Scan(&result.OrderID, &result.Status, &result.StartedAt, &result.PaymentStatus)
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if errors.Is(offerErr, pgx.ErrNoRows) {
			return errNotFound
		}

		if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&result.StartedAt); err != nil {
			return err
		}
		if !result.StartedAt.Before(offer.ExpiresAt) {
			return errOfferExpired
		}

		result.OrderID = uuid.New()
		err = tx.QueryRow(ctx, `INSERT INTO orders
			(id, offer_id, user_id, scooter_id, price_per_minute, price_unlock, deposit, status, started_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, 'ACTIVE', $8) RETURNING status, payment_status`,
			result.OrderID, offerID, userID, offer.ScooterID, offer.PricePerMinute, offer.PriceUnlock, offer.Deposit,
			result.StartedAt).Scan(&result.Status, &result.PaymentStatus)
		var dbErr *pgconn.PgError
		if errors.As(err, &dbErr) && dbErr.Code == "23505" && dbErr.ConstraintName == "orders_one_active_per_scooter" {
			return errScooterBusy
		}
		if err != nil {
			return err
		}

		// Inserting may have waited for a concurrent finish on the same scooter.
		err = tx.QueryRow(ctx, `WITH db_time AS (SELECT clock_timestamp() AS ts)
			UPDATE orders SET started_at = db_time.ts FROM db_time
			WHERE id = $1 AND db_time.ts < $2 RETURNING started_at`, result.OrderID, offer.ExpiresAt).
			Scan(&result.StartedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return errOfferExpired
		}
		if err != nil {
			return err
		}
		created = true
		return s.queue.Enqueue(ctx, tx, result.OrderID, payments.Hold, offer.Deposit)
	})
	result.StartedAt = result.StartedAt.UTC()
	return result, created, err
}

func (s *Service) view(ctx context.Context, userID string, orderID uuid.UUID) (viewResult, error) {
	var result viewResult
	var perMinute, unlock int64
	err := s.db.QueryRow(ctx, `SELECT status, started_at, finished_at, COALESCE(amount, 0),
		COALESCE(finished_at, clock_timestamp()), payment_status, price_per_minute, price_unlock
		FROM orders WHERE id = $1 AND user_id = $2`, orderID, userID).
		Scan(&result.Status, &result.StartedAt, &result.FinishedAt, &result.Amount, &result.CalculatedAt,
			&result.PaymentStatus, &perMinute, &unlock)
	if errors.Is(err, pgx.ErrNoRows) {
		return result, errNotFound
	}
	if err != nil {
		return result, err
	}
	if result.FinishedAt == nil {
		result.Amount, _, err = tripPrice(result.StartedAt, result.CalculatedAt, perMinute, unlock)
		if err != nil {
			return result, err
		}
	} else {
		finishedAt := result.FinishedAt.UTC()
		result.FinishedAt = &finishedAt
	}
	result.StartedAt = result.StartedAt.UTC()
	result.CalculatedAt = result.CalculatedAt.UTC()
	if result.PaymentStatus == "DEBT" {
		result.DebtAmount = &result.Amount
	}
	return result, nil
}

func (s *Service) finish(ctx context.Context, userID string, orderID uuid.UUID) (result finishResult, err error) {
	result.OrderID = orderID
	err = pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		var startedAt time.Time
		var finishedAt *time.Time
		var perMinute, unlock int64
		err := tx.QueryRow(ctx, `SELECT status, started_at, finished_at, COALESCE(amount, 0),
			payment_status, price_per_minute, price_unlock FROM orders WHERE id = $1 AND user_id = $2 FOR UPDATE`,
			orderID, userID).Scan(&result.Status, &startedAt, &finishedAt, &result.Amount,
			&result.PaymentStatus, &perMinute, &unlock)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound
		}
		if err != nil {
			return err
		}
		if finishedAt != nil {
			result.FinishedAt = *finishedAt
			return nil
		}

		if err := tx.QueryRow(ctx, `SELECT GREATEST(clock_timestamp(), $1::timestamptz)`, startedAt).Scan(&result.FinishedAt); err != nil {
			return err
		}
		amount, free, err := tripPrice(startedAt, result.FinishedAt, perMinute, unlock)
		if err != nil {
			return err
		}
		result.Amount = amount
		result.Status = "FINISHED"
		if free {
			result.Status = "CANCELLED"
		}
		result.PaymentStatus = "PENDING"
		_, err = tx.Exec(ctx, `UPDATE orders SET status = $2, finished_at = $3, amount = $4, payment_status = $5
			WHERE id = $1`, orderID, result.Status, result.FinishedAt, result.Amount, result.PaymentStatus)
		if err != nil {
			return err
		}
		return s.queue.Enqueue(ctx, tx, orderID, payments.Settle, result.Amount)
	})
	result.FinishedAt = result.FinishedAt.UTC()
	return result, err
}
