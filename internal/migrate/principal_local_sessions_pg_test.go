package migrate

import (
	"testing"
	"time"
)

// CAMBR-DF198: 0099 adds principal_local_sessions, the table that lets a
// local-account sign-in survive a kernel restart (ENGINE-REQ-39). On a database
// migrated through 0099: a session row for a registered person is stored and
// read back; a second row with the same token hash, a row with an empty hash
// and a row for an unknown person are refused; deleting the person deletes its
// sessions; and the prune Login runs (expires_at <= now) can use the index.
func TestPrincipalLocalSessions0099_StoresAndCascades_Pg(t *testing.T) {
	ctx, pool, _ := guardPool(t)
	applyThrough(ctx, t, pool, 99)
	exec := func(q string, args ...any) error {
		_, err := pool.Exec(ctx, q, args...)
		return err
	}
	must := func(q string, args ...any) {
		t.Helper()
		if err := exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	must(`INSERT INTO principals (id, source, created_at, updated_at) VALUES ('op', 'local', now(), now())`)
	exp := time.Now().Add(time.Hour).UTC().Truncate(time.Microsecond)
	must(`INSERT INTO principal_local_sessions (token_hash, principal_id, expires_at) VALUES ('h1', 'op', $1)`, exp)

	var got time.Time
	if err := pool.QueryRow(ctx, `SELECT expires_at FROM principal_local_sessions WHERE token_hash = 'h1'`).Scan(&got); err != nil {
		t.Fatalf("reading the session back: %v", err)
	}
	if !got.Equal(exp) {
		t.Fatalf("expires_at = %v, want %v", got, exp)
	}

	if err := exec(`INSERT INTO principal_local_sessions (token_hash, principal_id, expires_at) VALUES ('h1', 'op', now())`); err == nil {
		t.Error("a second session with the same token hash was stored")
	}
	if err := exec(`INSERT INTO principal_local_sessions (token_hash, principal_id, expires_at) VALUES ('', 'op', now())`); err == nil {
		t.Error("a session with an empty token hash was stored")
	}
	if err := exec(`INSERT INTO principal_local_sessions (token_hash, principal_id, expires_at) VALUES ('h2', 'nobody', now())`); err == nil {
		t.Error("a session for a person the registry does not hold was stored")
	}

	var idx int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_indexes
		WHERE tablename = 'principal_local_sessions' AND indexname = 'principal_local_sessions_expires_idx'`).Scan(&idx); err != nil || idx != 1 {
		t.Fatalf("the expiry index for the prune is missing (%d, %v)", idx, err)
	}

	must(`DELETE FROM principals WHERE id = 'op'`)
	var left int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM principal_local_sessions`).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Fatalf("deleting the person left %d sessions", left)
	}
}
