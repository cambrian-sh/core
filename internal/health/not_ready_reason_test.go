package health

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func healthzBody(c *Checker) (int, string) {
	rec := httptest.NewRecorder()
	c.HealthzHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	return rec.Code, rec.Body.String()
}

// CAMBR-DF92: /healthz carries the reason of the last failed probe, clears it on
// recovery, and says so while draining.
func TestHealthz_NotReadyReasonFollowsTheProbe(t *testing.T) {
	var down atomic.Bool
	down.Store(true)
	c := New(func(context.Context) error {
		if down.Load() {
			return errors.New("database unreachable: connection refused")
		}
		return nil
	})
	if code, body := healthzBody(c); code != http.StatusServiceUnavailable || body != "not ready: not probed yet\n" {
		t.Fatalf("before the first probe: %d %q", code, body)
	}
	ctx := context.Background()
	c.runProbe(ctx)
	if code, body := healthzBody(c); code != http.StatusServiceUnavailable || body != "not ready: database unreachable: connection refused\n" {
		t.Fatalf("database down: %d %q", code, body)
	}
	down.Store(false)
	c.runProbe(ctx)
	if code, body := healthzBody(c); code != http.StatusOK || body != "ok\n" || c.NotReadyReason() != "" {
		t.Fatalf("recovered: %d %q, reason %q", code, body, c.NotReadyReason())
	}
	c.Shutdown()
	if code, body := healthzBody(c); code != http.StatusServiceUnavailable || body != "not ready: shutting down\n" {
		t.Fatalf("after Shutdown: %d %q", code, body)
	}
}
