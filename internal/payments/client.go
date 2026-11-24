package payments

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
)

type resultKind uint8

const (
	uncertain resultKind = iota
	notSent
	notExecuted
	approved
	declined
)

type delivery struct {
	kind resultKind
	code string
}
type Client struct {
	endpoint string
	http     *http.Client
}

func NewClient(base string) (*Client, error) {
	u, err := url.ParseRequestURI(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("invalid provider URL")
	}
	return &Client{endpoint: strings.TrimRight(base, "/") + "/payments/operations", http: &http.Client{
		Timeout:       time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

func (c *Client) send(ctx context.Context, r Request, trace string) delivery {
	body, err := json.Marshal(r)
	if err != nil {
		return delivery{notSent, "ENCODING_ERROR"}
	}
	// The transport reports GotConn before it can write the payment request.
	var gotConn atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { gotConn.Store(true) },
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return delivery{notSent, "REQUEST_ERROR"}
	}
	// Prevent net/http from replaying a POST on a stale pooled connection.
	req.GetBody = nil
	req.Header.Set("Content-Type", "application/json")
	if trace != "" {
		req.Header.Set("X-Request-Id", trace)
	}
	res, err := c.http.Do(req)
	if err != nil {
		if !gotConn.Load() {
			return delivery{notSent, "NO_CONNECTION"}
		}
		return delivery{uncertain, "NO_RESPONSE"}
	}
	defer res.Body.Close()
	var reply Reply
	data, err := io.ReadAll(io.LimitReader(res.Body, 4097))
	if err != nil || len(data) > 4096 || json.Unmarshal(data, &reply) != nil {
		return delivery{uncertain, "INVALID_RESPONSE"}
	}
	if res.StatusCode == http.StatusServiceUnavailable && reply.Code == NotExecuted {
		return delivery{notExecuted, reply.Code}
	}
	if res.StatusCode == http.StatusOK {
		switch reply.Code {
		case OK:
			return delivery{approved, reply.Code}
		case Insufficient, Closed:
			return delivery{declined, reply.Code}
		}
	}
	// A conflicting key can already have a financial effect. Keep it unresolved.
	return delivery{uncertain, "UNEXPECTED_RESPONSE"}
}
