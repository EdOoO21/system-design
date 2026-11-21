package payments

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestTransition(t *testing.T) {
	cases := []struct {
		name       string
		op         OpType
		amount     int64
		previous   bool
		kind       resultKind
		state, pay string
		unknown    bool
	}{
		{"hold ok", Hold, 100, false, approved, "SUCCEEDED", "HELD", false},
		{"hold declined", Hold, 100, false, declined, "DECLINED", "DEBT", false},
		{"hold timeout", Hold, 100, false, uncertain, "PENDING", "DEBT", false},
		{"settle declined", Settle, 20, true, declined, "DECLINED", "DEBT", false},
		{"settle confirmed", Settle, 20, true, approved, "SUCCEEDED", "PAID", false},
		{"not delivered", Settle, 20, false, notSent, "PENDING", "DEBT", false},
		{"lost reply", Settle, 20, false, uncertain, "PENDING", "PENDING", true},
		{"unknown then refused", Settle, 20, true, notExecuted, "PENDING", "PENDING", true},
		{"free cancellation", Settle, 0, false, notExecuted, "PENDING", "PENDING", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			state, pay, unknown := transition(job{Request: Request{Type: c.op, Amount: c.amount}, unknown: c.previous}, delivery{kind: c.kind})
			if state != c.state || pay != c.pay || unknown != c.unknown {
				t.Fatalf("got %s %s %t", state, pay, unknown)
			}
		})
	}
}

func TestBackoff(t *testing.T) {
	for i := 1; i < 100; i++ {
		limit := min(time.Second<<min(i-1, 6), time.Minute)
		if d := retryDelay(i); d < limit/2 || d > limit {
			t.Fatalf("attempt %d delay %v", i, d)
		}
	}
}

func TestNoRedirectOrHiddenRetry(t *testing.T) {
	for _, drop := range []bool{false, true} {
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			if drop {
				panic(http.ErrAbortHandler)
			}
			http.Redirect(w, r, "/other", 307)
		}))
		c, err := NewClient(server.URL)
		if err != nil {
			t.Fatal(err)
		}
		r := Request{OrderID: uuid.New(), UserID: "demo", Type: Settle, Amount: 10}
		r.OperationID = r.Key()
		got := c.send(context.Background(), r, "")
		server.Close()
		if got.kind != uncertain || calls.Load() != 1 {
			t.Fatalf("drop=%t result=%v calls=%d", drop, got, calls.Load())
		}
	}
}

func TestSettleTimeoutBeforeConnection(t *testing.T) {
	client, err := NewClient("http://payments.test")
	if err != nil {
		t.Fatal(err)
	}
	releaseDial := make(chan struct{})
	defer close(releaseDial)
	client.http.Transport = &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-releaseDial:
			return nil, context.Canceled
		}
	}}
	client.http.Timeout = 100 * time.Millisecond
	op := job{Request: Request{OrderID: uuid.New(), UserID: "rider", Type: Settle, Amount: 70}}
	op.OperationID = op.Key()
	result := client.send(t.Context(), op.Request, "")
	if result.kind != notSent {
		t.Fatalf("no connection established, got %+v", result)
	}
	state, pay, unknown := transition(op, result)
	if state != "PENDING" || pay != "DEBT" || unknown {
		t.Fatalf("first attempt: %s, %s, unknown=%t", state, pay, unknown)
	}
	op.unknown = true
	state, pay, unknown = transition(op, result)
	if state != "PENDING" || pay != "PENDING" || !unknown {
		t.Fatalf("after an earlier lost reply: %s, %s, unknown=%t", state, pay, unknown)
	}
}

func TestSettleTimeoutAfterRequest(t *testing.T) {
	var received atomic.Bool
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		received.Store(true)
		<-release
	}))
	defer server.Close()
	defer close(release)
	client, err := NewClient(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	op := job{Request: Request{OrderID: uuid.New(), UserID: "rider", Type: Settle, Amount: 70}}
	op.OperationID = op.Key()
	result := client.send(t.Context(), op.Request, "")
	state, pay, unknown := transition(op, result)
	if !received.Load() || result.kind != uncertain || state != "PENDING" || pay != "PENDING" || !unknown {
		t.Fatalf("received=%t, result=%+v, state=%s, payment=%s, unknown=%t", received.Load(), result, state, pay, unknown)
	}
}
