package payments

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var ErrAmountConflict = errors.New("operation already exists with another amount")

type Queue struct{}

var _ PaymentQueue = Queue{}

func (Queue) Enqueue(ctx context.Context, tx pgx.Tx, orderID uuid.UUID, op OpType, amount int64) error {
	if orderID == uuid.Nil || (op != Hold && op != Settle) || amount < 0 {
		return errors.New("invalid payment operation")
	}
	tag, err := tx.Exec(ctx, `INSERT INTO payment_operations (order_id,type,amount,request_id)
        VALUES ($1,$2,$3,$4) ON CONFLICT (order_id,type) DO NOTHING`, orderID, op, amount, requestID(ctx))
	if err != nil || tag.RowsAffected() == 1 {
		return err
	}
	var old int64
	err = tx.QueryRow(ctx, `SELECT amount FROM payment_operations WHERE order_id=$1 AND type=$2`, orderID, op).Scan(&old)
	if err == nil && old != amount {
		return ErrAmountConflict
	}
	return err
}

type job struct {
	Request
	id                          int64
	token                       uuid.UUID
	attempts                    int
	priorSend, unknown, skipped bool
	trace                       string
}

type store struct{ db *pgxpool.Pool }

// Lock the order first, then re-read the operation using a fresh READ COMMITTED snapshot.
func (s store) claim(ctx context.Context, lease time.Duration) (*job, error) {
	var j job
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var orderStatus string
		if err := tx.QueryRow(ctx, `SELECT o.id,o.user_id::text,o.status,p.id
            FROM payment_operations p JOIN orders o ON o.id=p.order_id
            WHERE p.state IN ('PENDING','PROCESSING') AND coalesce(p.lease_until,p.next_attempt_at)<=statement_timestamp()
            ORDER BY coalesce(p.lease_until,p.next_attempt_at),p.id
            LIMIT 1 FOR UPDATE OF o SKIP LOCKED`).Scan(&j.OrderID, &j.UserID, &orderStatus, &j.id); err != nil {
			return err
		}
		var expired bool
		if err := tx.QueryRow(ctx, `SELECT type,amount,attempts,possibly_sent,outcome_unknown,state='PROCESSING',request_id
            FROM payment_operations WHERE id=$1 AND state IN ('PENDING','PROCESSING')
            AND coalesce(lease_until,next_attempt_at)<=clock_timestamp() FOR UPDATE`, j.id).
			Scan(&j.Type, &j.Amount, &j.attempts, &j.priorSend, &j.unknown, &expired, &j.trace); err != nil {
			return err
		}
		if j.Type == Hold && orderStatus != "ACTIVE" && !j.priorSend {
			j.skipped = true
			_, err := tx.Exec(ctx, `UPDATE payment_operations SET state='SKIPPED' WHERE id=$1`, j.id)
			return err
		}
		j.token = uuid.New()
		j.OperationID = j.Key()
		j.attempts++
		j.unknown = j.unknown || (expired && j.Type == Settle)
		_, err := tx.Exec(ctx, `UPDATE payment_operations SET state='PROCESSING',lease_token=$2,
            lease_until=clock_timestamp()+make_interval(secs => $3),attempts=attempts+1,
            possibly_sent=true,outcome_unknown=$4 WHERE id=$1`, j.id, j.token, lease.Seconds(), j.unknown)
		if err == nil && j.Type == Settle {
			_, err = tx.Exec(ctx, `UPDATE orders SET payment_status='PENDING' WHERE id=$1`, j.OrderID)
		}
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &j, nil
}

func (s store) finish(ctx context.Context, j *job, r delivery, delay time.Duration) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var orderStatus string
		if err := tx.QueryRow(ctx, `SELECT status FROM orders WHERE id=$1 FOR UPDATE`, j.OrderID).Scan(&orderStatus); err != nil {
			return err
		}
		state, pay, unknown := transition(*j, r)
		tag, err := tx.Exec(ctx, `UPDATE payment_operations SET state=$3,lease_token=NULL,lease_until=NULL,
            next_attempt_at=clock_timestamp()+make_interval(secs => $4),
            possibly_sent=$5,outcome_unknown=$6,provider_result=nullif($7,'')
            WHERE id=$1 AND lease_token=$2 AND state='PROCESSING'`, j.id, j.token, state, delay.Seconds(),
			j.priorSend || r.kind != notSent, unknown, r.code)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		if j.Type == Hold && orderStatus != "ACTIVE" {
			return nil
		}
		_, err = tx.Exec(ctx, `UPDATE orders SET payment_status=$2 WHERE id=$1`, j.OrderID, pay)
		return err
	})
}

func SweepOffers(ctx context.Context, db *pgxpool.Pool) (int64, error) {
	tag, err := db.Exec(ctx, `WITH expired AS (SELECT id FROM offers WHERE expires_at<=statement_timestamp()
        ORDER BY expires_at LIMIT 500 FOR UPDATE SKIP LOCKED)
        DELETE FROM offers o USING expired e WHERE o.id=e.id`)
	return tag.RowsAffected(), err
}
