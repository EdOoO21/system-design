package paymentstub

import (
	"context"
	"errors"

	"github.com/EdOoO21/system-design/internal/payments"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var errConflict = errors.New("operation parameters conflict")

// execute never reports NOT_EXECUTED when the connection failed during COMMIT.
func (s *Service) execute(ctx context.Context, r payments.Request) (code string, err error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return payments.NotExecuted, err
	}
	defer tx.Rollback(ctx)
	code, err = s.apply(ctx, tx, r)
	if err != nil {
		return payments.NotExecuted, err
	}
	if err = tx.Commit(ctx); err != nil {
		return "UNKNOWN", err
	}
	return code, nil
}

func (s *Service) apply(ctx context.Context, tx pgx.Tx, r payments.Request) (string, error) {
	// Lock account then order: two orders of the same rider share available funds.
	_, err := tx.Exec(ctx, `INSERT INTO accounts(user_id,balance) VALUES($1,$2) ON CONFLICT DO NOTHING`, r.UserID, s.initialBalance)
	if err != nil {
		return "", err
	}
	var balance, allReserved int64
	if err = tx.QueryRow(ctx, `SELECT balance,reserved FROM accounts WHERE user_id=$1 FOR UPDATE`, r.UserID).Scan(&balance, &allReserved); err != nil {
		return "", err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO payment_orders(order_id,user_id) VALUES($1,$2) ON CONFLICT DO NOTHING`, r.OrderID, r.UserID); err != nil {
		return "", err
	}
	var owner string
	var reserve int64
	var closed bool
	if err = tx.QueryRow(ctx, `SELECT user_id,reserved,closed FROM payment_orders WHERE order_id=$1 FOR UPDATE`, r.OrderID).Scan(&owner, &reserve, &closed); err != nil {
		return "", err
	}
	if owner != r.UserID {
		return "", errConflict
	}
	var amount int64
	var result string
	err = tx.QueryRow(ctx, `SELECT amount,result FROM receipts WHERE operation_id=$1`, r.OperationID).Scan(&amount, &result)
	if err == nil {
		if amount != r.Amount {
			return "", errConflict
		}
		return result, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}

	result = payments.OK
	available := balance - allReserved
	if r.Type == payments.Hold {
		switch {
		case closed:
			result = payments.Closed
		case r.Amount > available:
			result = payments.Insufficient
		default:
			reserve = r.Amount
			allReserved += r.Amount
		}
	} else {
		if r.Amount > available+reserve {
			result = payments.Insufficient
		} else {
			balance -= r.Amount
		}
		allReserved -= reserve
		reserve = 0
		closed = true
	}
	if _, err = tx.Exec(ctx, `UPDATE accounts SET balance=$2,reserved=$3 WHERE user_id=$1`, owner, balance, allReserved); err != nil {
		return "", err
	}
	if _, err = tx.Exec(ctx, `UPDATE payment_orders SET reserved=$2,closed=$3 WHERE order_id=$1`, r.OrderID, reserve, closed); err != nil {
		return "", err
	}
	_, err = tx.Exec(ctx, `INSERT INTO receipts(operation_id,order_id,amount,result) VALUES($1,$2,$3,$4)`, r.OperationID, r.OrderID, r.Amount, result)
	return result, err
}

type Service struct {
	db             *pgxpool.Pool
	initialBalance int64
	fault          func(context.Context, payments.Request) Fault
}

func New(db *pgxpool.Pool, initialBalance int64, fault func(payments.Request) Fault) *Service {
	if fault == nil {
		return NewWithFaults(db, initialBalance, nil)
	}
	return NewWithFaults(db, initialBalance, func(_ context.Context, req payments.Request) Fault { return fault(req) })
}

func NewWithFaults(db *pgxpool.Pool, initialBalance int64, fault func(context.Context, payments.Request) Fault) *Service {
	return &Service{db: db, initialBalance: initialBalance, fault: fault}
}
