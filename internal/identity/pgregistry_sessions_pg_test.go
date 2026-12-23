package identity

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/testing/pgscratch"
)

// CAMBR-DF198: PgRegistry keeps local sessions in principal_local_sessions, so
// a PgRegistry over a NEW pool (a restarted kernel) reads a session that the
// first one stored. A session for a person the registry does not hold is
// ErrPrincipalNotFound, a deleted session is ErrNoSession, and deleting the
// person deletes its sessions.
func TestPgRegistry_SessionsOutliveThePool(t *testing.T) {
	if os.Getenv("PG_TEST_DSN") == "" {
		t.Skip("PG_TEST_DSN not set; skipping integration test that requires PostgreSQL")
	}
	ctx := context.Background()
	dsn, _ := pgscratch.Migrated(t)
	open := func() (*pgxpool.Pool, *PgRegistry) {
		t.Helper()
		pool, err := pgxpool.New(ctx, dsn)
		if err != nil {
			t.Fatal(err)
		}
		reg, err := NewPgRegistry(ctx, pool)
		if err != nil {
			pool.Close()
			t.Fatalf("NewPgRegistry: %v", err)
		}
		return pool, reg
	}
	pool1, first := open()
	t.Cleanup(func() {
		_, _ = pool1.Exec(context.Background(), `DELETE FROM principals WHERE id LIKE 'prtest-%'`)
		pool1.Close()
	})
	p, err := NewLocalAccounts(first, first).EnsureAccount(ctx, "prtest-pgsess", "pw", []string{"operator"})
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	s := LocalSession{TokenHash: tokenHash("tok-a"), PrincipalID: p.ID, ExpiresAt: now.Add(time.Hour)}
	if err := first.PutSession(ctx, s, now); err != nil {
		t.Fatalf("PutSession: %v", err)
	}
	if err := first.PutSession(ctx, LocalSession{TokenHash: tokenHash("tok-x"), PrincipalID: "prtest-nobody", ExpiresAt: now.Add(time.Hour)}, now); !errors.Is(err, domain.ErrPrincipalNotFound) {
		t.Fatalf("a session for an unknown person: %v, want ErrPrincipalNotFound", err)
	}

	pool2, second := open() // the restarted kernel
	t.Cleanup(pool2.Close)
	got, err := second.GetSession(ctx, s.TokenHash)
	if err != nil {
		t.Fatalf("GetSession over a new pool: %v", err)
	}
	if got.PrincipalID != p.ID || !got.ExpiresAt.Equal(s.ExpiresAt) {
		t.Fatalf("read back %+v, want %+v", got, s)
	}

	if err := second.DeleteSession(ctx, s.TokenHash); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	if _, err := first.GetSession(ctx, s.TokenHash); !errors.Is(err, ErrNoSession) {
		t.Fatalf("a deleted session: %v, want ErrNoSession", err)
	}

	if err := first.PutSession(ctx, LocalSession{TokenHash: tokenHash("tok-b"), PrincipalID: p.ID, ExpiresAt: now.Add(time.Hour)}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := pool1.Exec(ctx, `DELETE FROM principals WHERE id = $1`, p.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := second.GetSession(ctx, tokenHash("tok-b")); !errors.Is(err, ErrNoSession) {
		t.Fatalf("a session outlived its person: %v, want ErrNoSession", err)
	}
}
