package identity

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// Local-account sessions live in the credential store (CAMBR-DF198). Each case
// runs on the in-memory registry and, with PG_TEST_DSN, on Postgres: a second
// LocalAccounts over the same store is a restarted kernel.

// CAMBR-DF198: a session survives a restart until it is revoked or expires.
func TestLocalSessions_SurviveRestartUntilRevokedOrExpired(t *testing.T) {
	for name, reg := range registries(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			before := NewLocalAccounts(reg, reg)
			if _, err := before.EnsureAccount(ctx, "prtest-op", "pw", []string{"operator"}); err != nil {
				t.Fatal(err)
			}
			token, id, err := before.Login(ctx, "prtest-op", "pw")
			if err != nil {
				t.Fatal(err)
			}

			after := NewLocalAccounts(reg, reg)
			got, err := after.Resolve(ctx, token)
			if err != nil {
				t.Fatalf("token refused after restart: %v", err)
			}
			if got.Principal != id.Principal || !got.ExpiresAt.Equal(id.ExpiresAt) {
				t.Fatalf("after restart: %+v, want %+v", got, id)
			}

			// The store keeps the token's hash, never the token.
			if _, err := reg.GetSession(ctx, token); !errors.Is(err, ErrNoSession) {
				t.Fatalf("the raw token is a stored key: %v", err)
			}

			// Past its TTL the token is refused and its row is gone.
			later := NewLocalAccounts(reg, reg)
			later.now = func() time.Time { return time.Now().Add(SessionTTL + time.Minute) }
			if _, err := later.Resolve(ctx, token); !errors.Is(err, domain.ErrUnauthenticated) {
				t.Fatalf("expired token: %v, want unauthenticated", err)
			}
			if _, err := reg.GetSession(ctx, tokenHash(token)); !errors.Is(err, ErrNoSession) {
				t.Fatalf("expired session still stored: %v", err)
			}

			// A revoked token stays refused after a restart.
			token2, _, err := after.Login(ctx, "prtest-op", "pw")
			if err != nil {
				t.Fatal(err)
			}
			if err := after.Revoke(ctx, token2); err != nil {
				t.Fatal(err)
			}
			if _, err := NewLocalAccounts(reg, reg).Resolve(ctx, token2); !errors.Is(err, domain.ErrUnauthenticated) {
				t.Fatalf("revoked token after restart: %v, want unauthenticated", err)
			}
		})
	}
}

// CAMBR-DF198: a new sign-in prunes sessions that already expired.
func TestLocalSessions_LoginPrunesExpired(t *testing.T) {
	for name, reg := range registries(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			la := NewLocalAccounts(reg, reg)
			if _, err := la.EnsureAccount(ctx, "prtest-pr", "pw", nil); err != nil {
				t.Fatal(err)
			}
			old, _, err := la.Login(ctx, "prtest-pr", "pw")
			if err != nil {
				t.Fatal(err)
			}
			la.now = func() time.Time { return time.Now().Add(SessionTTL + time.Minute) }
			if _, _, err := la.Login(ctx, "prtest-pr", "pw"); err != nil {
				t.Fatal(err)
			}
			if _, err := reg.GetSession(ctx, tokenHash(old)); !errors.Is(err, ErrNoSession) {
				t.Fatalf("an expired session outlived the next sign-in: %v", err)
			}
		})
	}
}

// failingSessions is a registry whose session store does not answer.
type failingSessions struct{ *MemRegistry }

var errDown = errors.New("store down")

func (failingSessions) PutSession(context.Context, LocalSession, time.Time) error { return errDown }
func (failingSessions) GetSession(context.Context, string) (LocalSession, error) {
	return LocalSession{}, errDown
}
func (failingSessions) DeleteSession(context.Context, string) error { return errDown }

// CAMBR-DF198: a store that does not answer refuses, and says the store is
// unavailable rather than calling a good token invalid.
func TestLocalSessions_StoreDownFailsClosed(t *testing.T) {
	ctx := context.Background()
	mem := NewMemRegistry()
	if _, err := NewLocalAccounts(mem, mem).EnsureAccount(ctx, "op", "pw", nil); err != nil {
		t.Fatal(err)
	}
	down := failingSessions{mem}
	la := NewLocalAccounts(mem, down)
	if _, _, err := la.Login(ctx, "op", "pw"); !errors.Is(err, domain.ErrAuthUnavailable) {
		t.Fatalf("login with the session store down: %v, want auth unavailable", err)
	}
	// A token of the shape Login issues may be good, so it is not called invalid.
	wellFormed := strings.Repeat("ab", localTokenBytes)
	if _, err := la.Resolve(ctx, wellFormed); !errors.Is(err, domain.ErrAuthUnavailable) {
		t.Fatalf("resolve with the session store down: %v, want auth unavailable", err)
	}
	// A token Login could never have issued is bad whether or not the store answers.
	if _, err := la.Resolve(ctx, "never-issued"); !errors.Is(err, domain.ErrUnauthenticated) {
		t.Fatalf("malformed token with the session store down: %v, want unauthenticated", err)
	}
	if err := la.Revoke(ctx, wellFormed); err == nil {
		t.Fatal("revoke with the session store down reported success")
	}
}
