package payments

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type OpType string

const (
	Hold   OpType = "HOLD"
	Settle OpType = "SETTLE"
)

type PaymentQueue interface {
	Enqueue(context.Context, pgx.Tx, uuid.UUID, OpType, int64) error
}

// Request is the immutable input to one provider operation. Amount is in kopecks.
type Request struct {
	OperationID string    `json:"operation_id"`
	OrderID     uuid.UUID `json:"order_id"`
	UserID      string    `json:"user_id"`
	Type        OpType    `json:"type"`
	Amount      int64     `json:"amount"`
}

func (r Request) Key() string { return r.OrderID.String() + ":" + string(r.Type) }
func (r Request) Valid() bool {
	return r.OrderID != uuid.Nil && r.UserID != "" && (r.Type == Hold || r.Type == Settle) && r.OperationID == r.Key() && r.Amount >= 0
}

type Reply struct {
	Code string `json:"code"`
}

const (
	OK           = "OK"
	Insufficient = "INSUFFICIENT_FUNDS"
	Closed       = "ORDER_CLOSED"
	NotExecuted  = "NOT_EXECUTED"
)

type requestIDKey struct{}

func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestIDKey{}, id)
}

func requestID(ctx context.Context) string { v, _ := ctx.Value(requestIDKey{}).(string); return v }
