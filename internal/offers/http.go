package offers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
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
		r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
		status, response := s.createOffer(r)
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

func (s *Service) createOffer(r *http.Request) (int, any) {
	userID, key := r.Header.Get("X-User-Id"), r.Header.Get("Idempotency-Key")
	if !validLabel(userID) || !validLabel(key) || len(r.Header.Values("X-User-Id")) != 1 || len(r.Header.Values("Idempotency-Key")) != 1 {
		return http.StatusBadRequest, apiError{"BAD_REQUEST", "one X-User-Id and one Idempotency-Key are required"}
	}
	raw, err := io.ReadAll(r.Body)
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

	// Bound pool acquisition and row-lock waits as well as the source calls.
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	o, created, err := s.getOrCreate(ctx, userID, key, body.ScooterID)
	switch {
	case errors.Is(err, errScooter):
		return http.StatusServiceUnavailable, apiError{"SCOOTERS_UNAVAILABLE", "scooter data unavailable"}
	case errors.Is(err, errTariff):
		return http.StatusServiceUnavailable, apiError{"TARIFF_UNAVAILABLE", "zone tariff unavailable"}
	case err != nil:
		slog.WarnContext(r.Context(), "offer unavailable", "request_id", r.Header.Get("X-Request-Id"), "error", err)
		return http.StatusServiceUnavailable, apiError{"DATABASE_UNAVAILABLE", "offer unavailable"}
	case o.ScooterID != body.ScooterID:
		return http.StatusConflict, apiError{"IDEMPOTENCY_CONFLICT", "key already used for a different scooter"}
	case created:
		return http.StatusCreated, o
	default:
		return http.StatusOK, o
	}
}
