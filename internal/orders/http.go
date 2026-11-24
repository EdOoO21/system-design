package orders

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/EdOoO21/system-design/internal/payments"
	"github.com/EdOoO21/system-design/internal/platform"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

const orderRequestTimeout = 5 * time.Second

func (s *Service) Register(mux *http.ServeMux) {
	mux.HandleFunc("POST /orders/create", owned(s.handleStart))
	mux.HandleFunc("GET /orders/{id}", owned(s.handleView))
	mux.HandleFunc("POST /orders/{id}/finish", owned(s.handleFinish))
}

func owned(next func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		requestID := r.Header.Get("X-Request-Id")
		if requestID == "" {
			requestID = uuid.NewString()
		}
		w.Header().Set("X-Request-Id", requestID)
		userID, ok := platform.UserID(r.Header)
		if !ok {
			writeError(w, http.StatusBadRequest, "BAD_REQUEST", "one X-User-Id is required")
			return
		}
		// Leave time to send the error before platform.Serve's write deadline.
		ctx, cancel := context.WithTimeout(r.Context(), orderRequestTimeout)
		defer cancel()
		next(w, r.WithContext(payments.WithRequestID(ctx, requestID)), userID)
	}
}

func (s *Service) handleStart(w http.ResponseWriter, r *http.Request, userID string) {
	var input struct {
		OfferID uuid.UUID `json:"offer_id"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil || input.OfferID == uuid.Nil || decoder.Decode(new(json.RawMessage)) != io.EOF {
		writeError(w, http.StatusBadRequest, "BAD_REQUEST", "expected a JSON object with a valid offer_id")
		return
	}
	result, created, err := s.start(r.Context(), userID, input.OfferID)
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
		slog.InfoContext(r.Context(), "order started", "request_id", w.Header().Get("X-Request-Id"), "order_id", result.OrderID)
	}
	writeJSON(w, status, result)
}

func (s *Service) handleView(w http.ResponseWriter, r *http.Request, userID string) {
	orderID, err := uuid.Parse(r.PathValue("id"))
	if err != nil || orderID == uuid.Nil {
		writeError(w, http.StatusBadRequest, "BAD_REQUEST", "invalid order ID")
		return
	}
	result, err := s.view(r.Context(), userID, orderID)
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Service) handleFinish(w http.ResponseWriter, r *http.Request, userID string) {
	orderID, err := uuid.Parse(r.PathValue("id"))
	if err != nil || orderID == uuid.Nil {
		writeError(w, http.StatusBadRequest, "BAD_REQUEST", "invalid order ID")
		return
	}
	result, err := s.finish(r.Context(), userID, orderID)
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	slog.InfoContext(r.Context(), "order finish requested", "request_id", w.Header().Get("X-Request-Id"), "order_id", orderID)
	writeJSON(w, http.StatusOK, result)
}

func writeServiceError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, errNotFound):
		writeError(w, http.StatusNotFound, "NOT_FOUND", err.Error())
	case errors.Is(err, errOfferExpired):
		writeError(w, http.StatusConflict, "OFFER_EXPIRED", err.Error())
	case errors.Is(err, errScooterBusy):
		writeError(w, http.StatusConflict, "SCOOTER_BUSY", err.Error())
	default:
		slog.ErrorContext(r.Context(), "orders request failed", "request_id", w.Header().Get("X-Request-Id"), "error", err)
		if errors.Is(r.Context().Err(), context.DeadlineExceeded) || databaseUnavailable(err) {
			writeError(w, http.StatusServiceUnavailable, "DATABASE_UNAVAILABLE", "database unavailable")
			return
		}
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "unable to process order")
	}
}

func databaseUnavailable(err error) bool {
	var dbErr *pgconn.PgError
	if errors.As(err, &dbErr) {
		return strings.HasPrefix(dbErr.Code, "08") || strings.HasPrefix(dbErr.Code, "53") ||
			dbErr.Code == "57P01" || dbErr.Code == "57P02" || dbErr.Code == "57P03" || dbErr.Code == "25006"
	}
	var connectErr *pgconn.ConnectError
	var networkErr net.Error
	return errors.As(err, &connectErr) || errors.As(err, &networkErr) || pgconn.SafeToRetry(err) ||
		errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

func writeError(w http.ResponseWriter, status int, code, description string) {
	writeJSON(w, status, struct {
		Code        string `json:"code"`
		Description string `json:"description"`
	}{code, description})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
