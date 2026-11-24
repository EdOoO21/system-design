package sources

import (
	"context"
	"encoding/json"
	"io"
	"math/rand/v2"
	"net/http"
	"sync"
	"time"

	"github.com/EdOoO21/system-design/internal/payments"
	paymentstub "github.com/EdOoO21/system-design/stubs/payments"
)

type Faults struct {
	mu    sync.RWMutex
	rules map[string]faultRule
}

type faultRule struct {
	DelayMS   int             `json:"delay_ms"`
	ErrorRate float64         `json:"error_rate"`
	Mode      string          `json:"mode,omitempty"`
	Operation payments.OpType `json:"operation,omitempty"`
}

func NewFaults() *Faults { return &Faults{rules: make(map[string]faultRule)} }

func (f *Faults) rule(source string) faultRule {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.rules[source]
}

func (f *Faults) Set(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Source string `json:"source"`
		faultRule
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || decoder.Decode(new(json.RawMessage)) != io.EOF ||
		!input.faultRule.valid(input.Source) {
		reply(w, http.StatusBadRequest, map[string]string{"code": "INVALID_FAULT", "description": "invalid source, delay, error rate, payment mode or operation"})
		return
	}
	f.mu.Lock()
	f.rules[input.Source] = input.faultRule
	f.mu.Unlock()
	reply(w, http.StatusOK, input)
}

func (r faultRule) valid(source string) bool {
	if r.DelayMS < 0 || r.DelayMS > 10_000 || r.ErrorRate < 0 || r.ErrorRate > 1 {
		return false
	}
	switch source {
	case "scooters", "tariff-zones", "users", "configs":
		return r.Mode == "" && r.Operation == ""
	case "payments":
		return (r.Mode == "" || r.Mode == "before_execution" || r.Mode == "lose_reply_after_commit") &&
			(r.Operation == "" || r.Operation == payments.Hold || r.Operation == payments.Settle)
	default:
		return false
	}
}

func (r faultRule) wait(ctx context.Context) bool {
	if r.DelayMS == 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(time.Duration(r.DelayMS) * time.Millisecond)
	defer timer.Stop()
	select {
	case <-timer.C:
		return ctx.Err() == nil
	case <-ctx.Done():
		return false
	}
}

func (r faultRule) fails() bool { return r.ErrorRate > 0 && rand.Float64() < r.ErrorRate }

func (f *Faults) Payment(ctx context.Context, request payments.Request) paymentstub.Fault {
	rule := f.rule("payments")
	if (rule.Operation != "" && rule.Operation != request.Type) || !rule.wait(ctx) || !rule.fails() {
		return paymentstub.NoFault
	}
	if rule.Mode == "lose_reply_after_commit" {
		return paymentstub.LoseReplyAfterCommit
	}
	return paymentstub.BeforeExecution
}
