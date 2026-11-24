package paymentstub

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/EdOoO21/system-design/internal/payments"
)

type Fault uint8

const (
	NoFault Fault = iota
	BeforeExecution
	LoseReplyAfterCommit
)

// Register mounts only the payment module on the shared external-stubs mux.
// TODO(team 4): supply the current payment fault from POST /admin/faults via New.
func (s *Service) Register(mux *http.ServeMux) {
	mux.HandleFunc("POST /payments/operations", s.serve)
}

func decodeRequest(body io.Reader) (payments.Request, bool) {
	// A zero amount is valid only when explicitly supplied.
	var input struct {
		payments.Request
		Amount *int64 `json:"amount"`
	}
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if dec.Decode(&input) != nil || input.Amount == nil || dec.Decode(&struct{}{}) != io.EOF {
		return payments.Request{}, false
	}
	input.Request.Amount = *input.Amount
	return input.Request, input.Request.Valid()
}

func (s *Service) serve(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeRequest(http.MaxBytesReader(w, r.Body, 8192))
	if !ok {
		respond(w, 400, "INVALID_REQUEST")
		return
	}
	var mode Fault
	if s.fault != nil {
		mode = s.fault(req)
	}
	if mode == BeforeExecution {
		respond(w, 503, payments.NotExecuted)
		return
	}
	code, err := s.execute(r.Context(), req)
	if errors.Is(err, errConflict) {
		respond(w, 409, "IDEMPOTENCY_CONFLICT")
		return
	}
	if err != nil {
		respond(w, 503, code)
		return
	}
	if mode == LoseReplyAfterCommit {
		// net/http closes the connection (or resets the HTTP/2 stream) without a response.
		panic(http.ErrAbortHandler)
	}
	respond(w, 200, code)
}

func respond(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payments.Reply{Code: code})
}
