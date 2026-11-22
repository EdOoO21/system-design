package offers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"
	"unicode/utf8"
)

func validLabel(s string) bool {
	return len(s) <= 128 && utf8.ValidString(s) && strings.TrimSpace(s) != "" && !strings.ContainsAny(s, "\x00\r\n")
}

type apiError struct {
	Code        string `json:"code"`
	Description string `json:"description"`
}

// Register adds the offers endpoint to the rental API.
func (s *Service) Register(mux *http.ServeMux) {
	mux.HandleFunc("POST /offers", func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		ctx, cancel := context.WithDeadline(r.Context(), start.Add(2*time.Second))
		defer cancel()
		status, response := s.createOffer(w, r.WithContext(ctx))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if err := json.NewEncoder(w).Encode(response); err != nil {
			slog.DebugContext(r.Context(), "offer response interrupted", "error", err)
		}
		elapsed := time.Since(start)
		s.observeOffer(status, elapsed)
		log := slog.Default()
		if o, ok := response.(Offer); ok {
			log = log.With("offer_id", o.ID)
		}
		log.InfoContext(r.Context(), "offer request", "route", "POST /offers", "status", status,
			"request_id", r.Header.Get("X-Request-Id"), "duration_ms", elapsed.Milliseconds())
	})
}

func (s *Service) createOffer(w http.ResponseWriter, r *http.Request) (int, any) {
	ctx := r.Context()
	deadline, _ := ctx.Deadline()
	// A context deadline alone does not interrupt a blocked request body read.
	controller := http.NewResponseController(w)
	if err := controller.SetReadDeadline(deadline); err != nil {
		slog.ErrorContext(ctx, "cannot set offer read deadline", "error", err)
		return http.StatusInternalServerError, apiError{"INTERNAL_ERROR", "offer unavailable"}
	}
	userID := r.Header.Get("X-User-Id")
	if !validLabel(userID) || len(r.Header.Values("X-User-Id")) != 1 {
		return http.StatusBadRequest, apiError{"BAD_REQUEST", "one X-User-Id is required"}
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<10))
	if errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		if r.ProtoMajor == 1 {
			w.Header().Set("Connection", "close")
		}
		return http.StatusRequestTimeout, apiError{"REQUEST_TIMEOUT", "request body timed out"}
	}
	if err == nil {
		_ = controller.SetReadDeadline(time.Time{})
	}
	if err != nil || !utf8.Valid(raw) {
		return http.StatusBadRequest, apiError{"BAD_REQUEST", "invalid JSON request"}
	}
	var body struct {
		ScooterID string `json:"scooter_id"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(&body) != nil || dec.Decode(new(any)) != io.EOF || !validLabel(body.ScooterID) {
		return http.StatusBadRequest, apiError{"BAD_REQUEST", "expected a JSON object with scooter_id"}
	}

	quote, err := s.quote(ctx, userID, body.ScooterID)
	switch {
	case ctx.Err() != nil || !time.Now().Before(deadline):
		return http.StatusServiceUnavailable, apiError{"OFFER_TIMEOUT", "offer calculation timed out"}
	case errors.Is(err, errScooter):
		return http.StatusServiceUnavailable, apiError{"SCOOTERS_UNAVAILABLE", "scooter data unavailable"}
	case errors.Is(err, errTariff):
		return http.StatusServiceUnavailable, apiError{"TARIFF_UNAVAILABLE", "zone tariff unavailable"}
	case err != nil:
		slog.ErrorContext(ctx, "offer calculation failed", "request_id", r.Header.Get("X-Request-Id"), "error", err)
		return http.StatusInternalServerError, apiError{"INTERNAL_ERROR", "offer unavailable"}
	}

	o, err := s.insert(ctx, userID, quote)
	if err != nil {
		slog.WarnContext(ctx, "offer unavailable", "request_id", r.Header.Get("X-Request-Id"), "error", err)
		return http.StatusServiceUnavailable, apiError{"DATABASE_UNAVAILABLE", "offer unavailable"}
	}
	return http.StatusOK, o
}
