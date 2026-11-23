package orders

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type Offer struct {
	ScooterID      string
	PricePerMinute int64
	PriceUnlock    int64
	Deposit        int64
	ExpiresAt      time.Time
}

type OfferStore interface {
	// LockForStart holds the owned offer's row lock until tx ends. A missing or
	// foreign offer returns pgx.ErrNoRows. Expiration is checked by orders.
	LockForStart(ctx context.Context, tx pgx.Tx, offerID uuid.UUID, userID string) (Offer, error)
}

type PostgresOfferStore struct{}

func (PostgresOfferStore) LockForStart(ctx context.Context, tx pgx.Tx, offerID uuid.UUID, userID string) (Offer, error) {
	var offer Offer
	err := tx.QueryRow(ctx, `SELECT scooter_id::text, price_per_minute, price_unlock, deposit, expires_at
		FROM offers WHERE id = $1 AND user_id::text = $2 FOR UPDATE`, offerID, userID).
		Scan(&offer.ScooterID, &offer.PricePerMinute, &offer.PriceUnlock, &offer.Deposit, &offer.ExpiresAt)
	return offer, err
}
