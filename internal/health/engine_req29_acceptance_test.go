package health

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// ENGINE-REQ-29: when a dependency the kernel needs is unavailable, readiness
// shall be false and shall name the dependency.
//
// Given the database is down
// When a probe asks /healthz
// Then the answer is 503 and names the database
//
// Scenario: ENGINE-REQ-29 Not ready without database
func TestAcceptance_EngineReq29_NotReadyWithoutDatabase(t *testing.T) {
	// The probe app/boot_infrastructure.go installs: a ping of the database pool.
	c := New(func(context.Context) error {
		return errors.New("failed to connect to `host=localhost user=cambrian database=cambrian`: dial tcp 127.0.0.1:5432: connect: connection refused")
	})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	c.Start(ctx, 0)
	rec := httptest.NewRecorder()
	c.HealthzHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503", rec.Code)
	}
	if !strings.Contains(strings.ToLower(rec.Body.String()), "database") {
		t.Fatalf("readiness is false but does not name the database: %q", rec.Body.String())
	}
}
