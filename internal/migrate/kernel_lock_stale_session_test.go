package migrate

import (
	"context"
	"errors"
	"testing"
)

// CAMBR-DF295: the lock connection drops on the kernel's side, but the server
// has not ended the old session yet, so that session still holds the lock. The
// next check must not stop the kernel: the holder is this kernel's own old
// session. Once the session ends, the check takes the lock again.
//
// The order is fixed, not timed: the test hijacks the lock connection's socket.
// The kernel's pgx connection is then unusable, as after a drop, while the
// server session stays open and holds the lock until the test closes the socket.
func TestPg_KernelLock_OwnOldSessionDoesNotStopTheKernel(t *testing.T) {
	ctx, open, _ := scratchDB(t)
	pool := open()
	l, err := AcquireKernelLock(ctx, pool.Config().ConnConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()
	old, _ := lockBackendPID(ctx, t, pool)
	if old == 0 {
		t.Fatal("no backend holds the kernel lock after AcquireKernelLock")
	}

	l.mu.Lock()
	hj, err := l.conn.PgConn().Hijack()
	l.mu.Unlock()
	if err != nil {
		t.Fatalf("hijack the lock connection: %v", err)
	}
	socketOpen := true
	defer func() {
		if socketOpen {
			_ = hj.Conn.Close()
		}
	}()

	// The old session still holds the lock: the kernel must wait, not stop.
	if err := l.check(ctx); err != nil {
		t.Fatalf("check with this kernel's own old session holding the lock = %v, want nil (retry)", err)
	}
	if pid, _ := lockBackendPID(ctx, t, pool); pid != old {
		t.Fatalf("lock holder = %d, want the old session %d still holding it", pid, old)
	}

	// The old session ends: the next check takes the lock on a new session.
	_ = hj.Conn.Close()
	socketOpen = false
	eventually(t, "the old session to end", func() bool {
		pid, _ := lockBackendPID(ctx, t, pool)
		return pid != old
	})
	eventually(t, "the kernel to take the lock again", func() bool {
		if err := l.check(ctx); err != nil {
			t.Fatalf("check after the old session ended = %v", err)
		}
		pid, _ := lockBackendPID(ctx, t, pool)
		return pid != 0 && pid != old
	})
}

// A session of another kernel, opened with this kernel's own host and pid in
// its application name (two containers can share both), still stops the
// kernel: only the remembered session itself counts as this kernel's own.
func TestPg_KernelLock_ASameNamedOtherSessionStillStopsTheKernel(t *testing.T) {
	ctx, open, _ := scratchDB(t)
	pool := open()
	l, err := AcquireKernelLock(ctx, pool.Config().ConnConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()
	old, _ := lockBackendPID(ctx, t, pool)

	// The kernel's session ends for good, and another session with the same
	// application name takes the lock before the kernel's next check.
	terminate(ctx, t, pool, old)
	eventually(t, "the old session to end", func() bool { pid, _ := lockBackendPID(ctx, t, pool); return pid == 0 })
	other, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Release()
	if _, err := other.Exec(ctx, `SELECT set_config('application_name', $1, false)`, l.cc.RuntimeParams["application_name"]); err != nil {
		t.Fatal(err)
	}
	if _, err := other.Exec(ctx, `SELECT pg_advisory_lock($1)`, KernelLockKey); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = other.Exec(context.Background(), `SELECT pg_advisory_unlock($1)`, KernelLockKey) }()

	if err := l.check(ctx); !errors.Is(err, ErrDatabaseHeld) {
		t.Fatalf("check with another session holding the lock = %v, want ErrDatabaseHeld", err)
	}
}
