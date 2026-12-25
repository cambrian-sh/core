package migrate

import (
	"errors"
	"testing"
	"time"
)

// CAMBR-DF295: a backend pid can be reused by a later session, so the kernel's
// own old session is the remembered pid AND its start time. A session with the
// remembered pid but another start time is not this kernel's: the check stops
// the kernel, as for any other holder.
func TestPg_KernelLock_ASessionWithTheSamePidButAnotherStartIsNotOurs(t *testing.T) {
	ctx, open, _ := scratchDB(t)
	pool := open()
	l, err := AcquireKernelLock(ctx, pool.Config().ConnConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()

	l.mu.Lock()
	hj, err := l.conn.PgConn().Hijack()
	l.session.start = l.session.start.Add(-time.Hour) // as if the pid had been reused
	l.mu.Unlock()
	if err != nil {
		t.Fatalf("hijack the lock connection: %v", err)
	}
	defer func() { _ = hj.Conn.Close() }()

	if err := l.check(ctx); !errors.Is(err, ErrDatabaseHeld) {
		t.Fatalf("check with a same-pid session of another start = %v, want ErrDatabaseHeld", err)
	}
}
