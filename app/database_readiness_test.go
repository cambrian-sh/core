package app

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// CAMBR-DF92: the boot readiness probe names the database, whatever the driver
// says, and passes a healthy ping through.
func TestDatabaseReadiness_NamesTheDatabase(t *testing.T) {
	refused := errors.New("dial tcp 127.0.0.1:5432: connect: connection refused")
	err := databaseReadiness(func(context.Context) error { return refused })(context.Background())
	if err == nil || !strings.HasPrefix(err.Error(), "database unreachable: ") || !errors.Is(err, refused) {
		t.Fatalf("down: %v", err)
	}
	if err := databaseReadiness(func(context.Context) error { return nil })(context.Background()); err != nil {
		t.Fatalf("up: %v", err)
	}
}
