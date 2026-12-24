package migrate

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// The kernel lock (kernel_lock.go, CAMBR-DF210, ENGINE-REQ-70).

func TestKernelLockKey_IsCbkernelASCIIAndNotTheMigrationKey(t *testing.T) {
	var b [8]byte
	for i := range b {
		b[i] = byte(uint64(KernelLockKey) >> (56 - 8*i))
	}
	if string(b[:]) != "cbkernel" {
		t.Fatalf("KernelLockKey bytes = %q; the documented key is ASCII \"cbkernel\"", b)
	}
	if KernelLockKey == MigrationLockKey {
		t.Fatal("the kernel lock must not share the migration lock's key: a running kernel would block every migrate up")
	}
}

func TestKernelApplicationName_NamesHostAndPidWithinPostgresLimit(t *testing.T) {
	if got := KernelApplicationName("box-1", 4242); got != "cambrian-kernel box-1 pid 4242" {
		t.Fatalf("application name = %q", got)
	}
	long := KernelApplicationName(strings.Repeat("h", 100), 1)
	if len(long) != pgMaxIdentifier || !strings.HasPrefix(long, "cambrian-kernel hhh") {
		t.Fatalf("a long host must be cut to %d bytes, got %d: %q", pgMaxIdentifier, len(long), long)
	}
}

func TestAcquireKernelLock_NilConfig(t *testing.T) {
	if _, err := AcquireKernelLock(context.Background(), nil); err == nil {
		t.Fatal("a nil config must be refused, not panic")
	}
}

func TestKernelLock_ReleaseOnNilIsSafe(t *testing.T) {
	var l *KernelLock
	l.Release() // a boot that failed before the lock was taken releases a nil lock
}

func fastKernelLockCheck(t *testing.T) {
	t.Helper()
	prev := kernelLockCheckInterval
	kernelLockCheckInterval = 50 * time.Millisecond
	t.Cleanup(func() { kernelLockCheckInterval = prev })
}

// lockBackendPID is the backend pid holding the kernel lock, 0 when none holds it.
func lockBackendPID(ctx context.Context, t *testing.T, pool *pgxpool.Pool) (pid int32, app string) {
	t.Helper()
	err := pool.QueryRow(ctx, `
		SELECT l.pid, COALESCE(a.application_name, '')
		FROM pg_locks l LEFT JOIN pg_stat_activity a ON a.pid = l.pid
		WHERE l.locktype = 'advisory' AND l.granted AND l.objsubid = 1
		  AND l.database = (SELECT oid FROM pg_database WHERE datname = current_database())
		  AND l.classid::bigint = ($1::bigint >> 32)
		  AND l.objid::bigint = ($1::bigint & 4294967295)`, KernelLockKey).Scan(&pid, &app)
	if err != nil {
		return 0, ""
	}
	return pid, app
}

func terminate(ctx context.Context, t *testing.T, pool *pgxpool.Pool, pid int32) {
	t.Helper()
	var ok bool
	if err := pool.QueryRow(ctx, `SELECT pg_terminate_backend($1)`, pid).Scan(&ok); err != nil || !ok {
		t.Fatalf("terminate backend %d: ok=%v err=%v", pid, ok, err)
	}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting until %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A second kernel on the same database is refused, and the refusal names the holder
// (its application name carries the host and pid). Once the first releases, the
// next one gets in.
func TestPg_KernelLock_SecondKernelIsRefusedNamingTheHolder(t *testing.T) {
	ctx, open, name := scratchDB(t)
	pool := open()
	cc := pool.Config().ConnConfig

	first, err := AcquireKernelLock(ctx, cc)
	if err != nil {
		t.Fatalf("the first kernel could not take the lock: %v", err)
	}
	t.Cleanup(first.Release)

	_, err = AcquireKernelLock(ctx, cc)
	if !errors.Is(err, ErrDatabaseHeld) {
		t.Fatalf("a second kernel must be refused with ErrDatabaseHeld, got %v", err)
	}
	for _, want := range []string{"held by", "cambrian-kernel ", name} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("the refusal must contain %q: %v", want, err)
		}
	}

	first.Release()
	first.Release() // twice is safe
	next, err := AcquireKernelLock(ctx, cc)
	if err != nil {
		t.Fatalf("after Release the next kernel must get the lock: %v", err)
	}
	next.Release()
	if pid, _ := lockBackendPID(ctx, t, pool); pid != 0 {
		t.Fatalf("Release left backend %d holding the lock", pid)
	}
}

// The kernel lock never blocks a migration: the two keys are separate.
func TestPg_KernelLock_DoesNotBlockTheMigrationLock(t *testing.T) {
	ctx, open, _ := scratchDB(t)
	pool := open()
	l, err := AcquireKernelLock(ctx, pool.Config().ConnConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()
	if !lockFree(ctx, t, pool) {
		t.Fatal("a held kernel lock must leave the migration lock free")
	}
}

// The lock's connection drops while the kernel runs: the next check takes the lock
// again on a new connection, and Watch keeps running.
func TestPg_KernelLock_DroppedConnectionIsRetaken(t *testing.T) {
	fastKernelLockCheck(t)
	ctx, open, _ := scratchDB(t)
	pool := open()
	l, err := AcquireKernelLock(ctx, pool.Config().ConnConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()
	watched := make(chan error, 1)
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() { watched <- l.Watch(wctx) }()

	before, _ := lockBackendPID(ctx, t, pool)
	if before == 0 {
		t.Fatal("no backend holds the kernel lock after AcquireKernelLock")
	}
	terminate(ctx, t, pool, before)
	eventually(t, "the lock is held again by a new backend", func() bool {
		pid, app := lockBackendPID(ctx, t, pool)
		return pid != 0 && pid != before && strings.HasPrefix(app, "cambrian-kernel ")
	})
	select {
	case err := <-watched:
		t.Fatalf("Watch stopped after a retake it should survive: %v", err)
	default:
	}

	// Release stops Watch with no error and frees the lock.
	l.Release()
	select {
	case err := <-watched:
		if err != nil {
			t.Fatalf("Watch after Release = %v, want nil", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Watch did not return after Release")
	}
	if pid, _ := lockBackendPID(ctx, t, pool); pid != 0 {
		t.Fatalf("Release left backend %d holding the lock", pid)
	}
}

// The lock's connection drops and another kernel takes the lock before this one can
// retake it: Watch returns ErrDatabaseHeld, which stops the kernel.
//
// The other kernel queues a blocking pg_advisory_lock BEFORE the drop, so Postgres
// grants it the moment the first session ends: the order is fixed, not a race.
func TestPg_KernelLock_LostToAnotherKernelStopsWatch(t *testing.T) {
	fastKernelLockCheck(t)
	ctx, open, _ := scratchDB(t)
	pool := open()
	l, err := AcquireKernelLock(ctx, pool.Config().ConnConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()
	holder, _ := lockBackendPID(ctx, t, pool)

	other, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Release()
	if _, err := other.Exec(ctx, `SET application_name = 'cambrian-kernel other-host pid 7'`); err != nil {
		t.Fatal(err)
	}
	var otherPID int32
	if err := other.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&otherPID); err != nil {
		t.Fatal(err)
	}
	queued := make(chan error, 1)
	go func() {
		_, err := other.Exec(ctx, `SELECT pg_advisory_lock($1)`, KernelLockKey)
		queued <- err
	}()
	eventually(t, "the other kernel waits for the lock", func() bool {
		var waiting bool
		_ = pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE pid = $1 AND locktype = 'advisory' AND NOT granted)`,
			otherPID).Scan(&waiting)
		return waiting
	})

	watched := make(chan error, 1)
	go func() { watched <- l.Watch(ctx) }()
	terminate(ctx, t, pool, holder)
	if err := <-queued; err != nil {
		t.Fatalf("the other kernel did not get the lock: %v", err)
	}
	select {
	case err := <-watched:
		if !errors.Is(err, ErrDatabaseHeld) {
			t.Fatalf("Watch = %v, want ErrDatabaseHeld", err)
		}
		if !strings.Contains(err.Error(), "other-host") {
			t.Fatalf("the error must name the kernel that holds the lock now: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("Watch kept running after another kernel took the lock")
	}
}
