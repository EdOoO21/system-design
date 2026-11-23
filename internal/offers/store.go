package offers

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Offer holds the prices agreed at creation. ScooterID and ZoneID are for internal consumers.
type Offer struct {
	ID             uuid.UUID `json:"offer_id"`
	ScooterID      string    `json:"-"`
	ZoneID         string    `json:"-"`
	PricePerMinute int64     `json:"price_per_minute"`
	PriceUnlock    int64     `json:"price_unlock"`
	Deposit        int64     `json:"deposit"`
	ExpiresAt      time.Time `json:"expires_at"`
	UserFallback   bool      `json:"user_fallback"`
}

const offerColumns = `id, scooter_id, zone_id, price_per_minute, price_unlock, deposit, expires_at, user_fallback`

func readOffer(row pgx.Row) (Offer, error) {
	var o Offer
	err := row.Scan(&o.ID, &o.ScooterID, &o.ZoneID, &o.PricePerMinute, &o.PriceUnlock, &o.Deposit, &o.ExpiresAt, &o.UserFallback)
	o.ExpiresAt = o.ExpiresAt.UTC()
	return o, err
}

// OfferStore is the part of the offer module used by the order service.
type OfferStore interface {
	LockForStart(ctx context.Context, tx pgx.Tx, offerID uuid.UUID, userID string) (Offer, error)
}

// Store uses the order service's transaction.
type Store struct{}

var _ OfferStore = Store{}

// LockForStart also returns expired offers. The order transaction decides whether this is a retry.
func (Store) LockForStart(ctx context.Context, tx pgx.Tx, offerID uuid.UUID, userID string) (Offer, error) {
	return readOffer(tx.QueryRow(ctx, "SELECT "+offerColumns+`
		FROM offers WHERE id = $1 AND user_id = $2 FOR UPDATE`, offerID, userID))
}

func (s *Service) insert(ctx context.Context, userID string, q Offer) (Offer, error) {
	return readOffer(s.db.QueryRow(ctx, `
		INSERT INTO offers (user_id, scooter_id, zone_id, price_per_minute, price_unlock,
			deposit, user_fallback, created_at, expires_at)
		SELECT $1, $2, $3, $4, $5, $6, $7, t, t + interval '120 seconds'
		FROM clock_timestamp() AS t
		RETURNING `+offerColumns, userID, q.ScooterID, q.ZoneID, q.PricePerMinute,
		q.PriceUnlock, q.Deposit, q.UserFallback))
}
