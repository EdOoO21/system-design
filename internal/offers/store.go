package offers

import (
	"context"
	"errors"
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
const byRequestKey = ` FROM offers WHERE user_id = $1 AND request_key = $2`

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

func (s *Service) liveOffer(ctx context.Context, userID, key string) (Offer, error) {
	return readOffer(s.db.QueryRow(ctx, "SELECT "+offerColumns+byRequestKey+
		" AND expires_at > clock_timestamp()", userID, key))
}

func (s *Service) getOrCreate(ctx context.Context, userID, key, scooterID string) (Offer, bool, error) {
	o, err := s.liveOffer(ctx, userID, key)
	if !errors.Is(err, pgx.ErrNoRows) {
		return o, false, err
	}

	quote, err := s.quote(ctx, userID, scooterID)
	if err != nil {
		// A concurrent request may have committed the offer while the source was failing.
		o, lookupErr := s.liveOffer(ctx, userID, key)
		if !errors.Is(lookupErr, pgx.ErrNoRows) {
			return o, false, lookupErr
		}
		return Offer{}, false, err
	}

	var created bool
	err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var id uuid.UUID
		err := tx.QueryRow(ctx, `
			INSERT INTO offers (user_id, request_key, scooter_id, zone_id, price_per_minute,
				price_unlock, deposit, user_fallback)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
			ON CONFLICT (user_id, request_key) DO UPDATE SET
				id = DEFAULT, scooter_id = EXCLUDED.scooter_id, zone_id = EXCLUDED.zone_id,
				price_per_minute = EXCLUDED.price_per_minute, price_unlock = EXCLUDED.price_unlock,
				deposit = EXCLUDED.deposit, user_fallback = EXCLUDED.user_fallback
			WHERE offers.expires_at <= clock_timestamp()
			RETURNING id`, userID, key, quote.ScooterID, quote.ZoneID, quote.PricePerMinute,
			quote.PriceUnlock, quote.Deposit, quote.UserFallback).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			// ON CONFLICT locked the live offer. A fresh READ COMMITTED snapshot sees its price.
			o, err = readOffer(tx.QueryRow(ctx, "SELECT "+offerColumns+byRequestKey, userID, key))
			return err
		}
		if err != nil {
			return err
		}
		// INSERT defaults can run before a unique-index wait. Start the entire TTL after it.
		o, err = readOffer(tx.QueryRow(ctx, `
			UPDATE offers SET (created_at, expires_at) = (
				SELECT t, t + interval '120 seconds' FROM clock_timestamp() AS t
			) WHERE id = $1 RETURNING `+offerColumns, id))
		created = true
		return err
	})
	return o, created, err
}
