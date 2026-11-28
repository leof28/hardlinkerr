// Package httpx is a small HTTP client with retries, backoff and rate limiting.
package httpx

import (
	"context"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net/http"
	"sync"
	"time"
)

// Client wraps http.Client with retry, backoff and optional rate limiting.
type Client struct {
	HTTP       *http.Client
	MaxRetries int
	BaseDelay  time.Duration
	MaxDelay   time.Duration

	mu       sync.Mutex
	interval time.Duration
	next     time.Time
}

// New creates a client. Connections are pooled and reused across requests.
func New(timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConnsPerHost = 16
	return &Client{
		HTTP:       &http.Client{Timeout: timeout, Transport: tr},
		MaxRetries: 3,
		BaseDelay:  300 * time.Millisecond,
		MaxDelay:   8 * time.Second,
	}
}

// WithRateLimit sets a minimum interval between request starts (safe for concurrent use).
func (c *Client) WithRateLimit(interval time.Duration) *Client {
	c.interval = interval
	return c
}

func (c *Client) wait(ctx context.Context) error {
	if c.interval <= 0 {
		return nil
	}
	c.mu.Lock()
	now := time.Now()
	slot := c.next
	if slot.Before(now) {
		slot = now
	}
	c.next = slot.Add(c.interval)
	c.mu.Unlock()
	if d := time.Until(slot); d > 0 {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
	return nil
}

// Get performs a GET with headers and returns the body. Retries 429/5xx/network errors.
func (c *Client) Get(ctx context.Context, url string, headers map[string]string) ([]byte, int, error) {
	var lastErr error
	for attempt := 0; attempt <= c.MaxRetries; attempt++ {
		if attempt > 0 {
			if err := c.backoff(ctx, attempt); err != nil {
				return nil, 0, err
			}
		}
		if err := c.wait(ctx); err != nil {
			return nil, 0, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, 0, err
		}
		req.Header.Set("Accept", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := c.HTTP.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, 0, ctx.Err()
			}
			lastErr = err
			continue
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 256<<20))
		resp.Body.Close()
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			lastErr = fmt.Errorf("HTTP %d: %s", resp.StatusCode, truncate(body, 200))
			continue
		}
		if resp.StatusCode >= 400 {
			return body, resp.StatusCode, fmt.Errorf("HTTP %d: %s", resp.StatusCode, truncate(body, 200))
		}
		return body, resp.StatusCode, nil
	}
	return nil, 0, fmt.Errorf("échec après %d tentatives: %w", c.MaxRetries+1, lastErr)
}

func (c *Client) backoff(ctx context.Context, attempt int) error {
	d := float64(c.BaseDelay) * math.Pow(2, float64(attempt-1))
	if d > float64(c.MaxDelay) {
		d = float64(c.MaxDelay)
	}
	d *= 0.75 + 0.5*rand.Float64()
	t := time.NewTimer(time.Duration(d))
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func truncate(b []byte, n int) string {
	if len(b) <= n {
		return string(b)
	}
	return string(b[:n]) + "…"
}
