package migrate

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// The kernel lock (CAMBR-DF210, ENGINE-REQ-70; owner decision CAMBR-QN40: "a lock
// held for as long as the kernel runs").
//
// Two kernels on one database both run their background workers (sweepers, the
// retention worker, lease reapers, schedulers) over the same rows, and nothing told
// the operator that a second one was running. A booting kernel therefore takes this
// session advisory lock before it touches the schema and holds it until it shuts
// down. A second kernel finds it taken, names the holder and refuses to boot.
//
// Like the migration lock (lock.go) it is a SESSION lock on a dedicated connection,
// not a pool connection: a kernel that crashes loses its session and Postgres frees
// the lock, so a crashed kernel never blocks its replacement. Its key differs from
// MigrationLockKey, so a kernel that holds it still takes the migration lock, and
// `orchestrator migrate up` (which takes only the migration lock) is not refused.
// The lock connection's application_name names the host and pid, which is what the
// refusal reports (pg_stat_activity also gives the client address).
//
// The connection can drop while the kernel lives (a Postgres restart, a network cut,
// an idle-session timeout); the lock goes with it, and a second kernel could then
// start. Watch checks the connection; when it is gone it opens a new one and takes
// the lock again. If another kernel took it in between, Watch returns an error and
// the kernel stops: the one that holds the lock is the one that runs. While
// Postgres cannot be reached Watch keeps trying (the pool fails then too).
//
// Rejected: a row in a table with a heartbeat (a crashed kernel leaves a stale row
// that someone must judge dead; the session lock needs no judgement); taking the
// lock only at boot and never checking it (a dropped connection would silently let
// a second kernel in — the case the owner asked to cover).

// KernelLockKey is the advisory lock key a running kernel holds: the ASCII bytes of
// "cbkernel" as a big-endian int64.
const KernelLockKey int64 = 0x63626b65726e656c

// ErrDatabaseHeld is returned (wrapped) when another kernel holds the kernel lock.
var ErrDatabaseHeld = errors.New("the database is in use by another kernel")

// kernelLockCheckInterval is how often Watch checks the lock connection; a variable
// so tests can shorten it.
var kernelLockCheckInterval = 5 * time.Second

// kernelLockProbeTimeout bounds one check of the lock connection. A probe that times
// out breaks the connection (pgx expires its deadline), which frees the lock; the
// next check then retakes it.
const kernelLockProbeTimeout = 5 * time.Second

// pgMaxIdentifier is Postgres' NAMEDATALEN-1: a longer application_name is cut.
const pgMaxIdentifier = 63

// KernelLock is the held kernel lock. Watch and Release may run concurrently.
type KernelLock struct {
	cc *pgx.ConnConfig
	// base is the acquiring context without its cancel: Release has no ctx of its
	// own and must still close the connection after the boot context ended.
	base context.Context

	mu   sync.Mutex
	conn *pgx.Conn // nil after a drop until the lock is retaken
	// session is the server session that took the lock last. After a drop the
	// server can keep that session, and so the lock, for a while; check must then
	// wait for it, not stop the kernel (CAMBR-DF295).
	session lockSession

	stopOnce sync.Once
	stop     chan struct{}
}

// KernelApplicationName is the application_name of the lock connection: what a
// refused kernel reports as the holder.
func KernelApplicationName(host string, pid int) string {
	name := fmt.Sprintf("cambrian-kernel %s pid %d", host, pid)
	if len(name) > pgMaxIdentifier {
		name = name[:pgMaxIdentifier]
	}
	return name
}

// AcquireKernelLock takes the kernel lock on the database cc names, on a connection
// of its own (cc is copied, never shared). It does not wait: if another kernel
// holds the lock it returns an error wrapping ErrDatabaseHeld that names the holder.
func AcquireKernelLock(ctx context.Context, cc *pgx.ConnConfig) (*KernelLock, error) {
	if cc == nil {
		return nil, errors.New("migrate: nil connection config for the kernel lock")
	}
	own := cc.Copy()
	if own.RuntimeParams == nil {
		own.RuntimeParams = map[string]string{}
	}
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "unknown-host"
	}
	own.RuntimeParams["application_name"] = KernelApplicationName(host, os.Getpid())

	l := &KernelLock{cc: own, base: context.WithoutCancel(ctx), stop: make(chan struct{})}
	conn, err := l.take(ctx)
	if err != nil {
		return nil, err
	}
	l.conn = conn
	return l, nil
}

// take opens a connection and takes the lock on it. It returns the connection that
// holds the lock, or an error wrapping ErrDatabaseHeld, or a connection error.
func (l *KernelLock) take(ctx context.Context) (*pgx.Conn, error) {
	conn, err := pgx.ConnectConfig(ctx, l.cc)
	if err != nil {
		return nil, fmt.Errorf("migrate: open the kernel-lock connection: %w", err)
	}
	var got bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, KernelLockKey).Scan(&got); err != nil {
		closeQuietly(ctx, conn)
		return nil, fmt.Errorf("migrate: try the kernel lock: %w", err)
	}
	if !got {
		if l.session.held(context.WithoutCancel(ctx), conn) {
			closeQuietly(ctx, conn)
			return nil, errOwnOldSession
		}
		holder := lockHolder(context.WithoutCancel(ctx), conn, KernelLockKey)
		closeQuietly(ctx, conn)
		return nil, fmt.Errorf("%w: database %q is held by %s. Stop that kernel, or point this one at "+
			"another database (database.dbname)", ErrDatabaseHeld, l.cc.Database, holder)
	}
	s, err := currentSession(ctx, conn)
	if err != nil {
		closeQuietly(ctx, conn)
		return nil, fmt.Errorf("migrate: read the kernel-lock session: %w", err)
	}
	l.session = s
	return conn, nil
}

// errOwnOldSession: the lock is held by the session this kernel took it on,
// which the server has not ended yet after a drop. Not lost: check retries.
var errOwnOldSession = errors.New("the kernel lock is still held by this kernel's previous session")

// lockSession names one server session: its backend pid and start time. A pid
// alone can be reused by a later session, and the application name (host and
// pid) can be the same in two containers, so both are compared (CAMBR-DF295).
type lockSession struct {
	pid   int32
	start time.Time
}

func currentSession(ctx context.Context, conn *pgx.Conn) (lockSession, error) {
	qctx, cancel := context.WithTimeout(ctx, kernelLockProbeTimeout)
	defer cancel()
	var s lockSession
	err := conn.QueryRow(qctx, `SELECT pid, backend_start FROM pg_stat_activity WHERE pid = pg_backend_pid()`).Scan(&s.pid, &s.start)
	return s, err
}

// held reports whether the session s still holds the kernel lock, read on conn.
// A zero s (no session yet) or a failed query reports false: the caller then
// treats the holder as another kernel, as before.
func (s lockSession) held(ctx context.Context, conn *pgx.Conn) bool {
	if s.pid == 0 {
		return false
	}
	qctx, cancel := context.WithTimeout(ctx, kernelLockProbeTimeout)
	defer cancel()
	var held bool
	err := conn.QueryRow(qctx, `
		SELECT EXISTS (SELECT 1 FROM pg_locks l JOIN pg_stat_activity a ON a.pid = l.pid
		 WHERE l.locktype = 'advisory' AND l.granted AND l.objsubid = 1
		   AND l.database = (SELECT oid FROM pg_database WHERE datname = current_database())
		   AND l.classid::bigint = ($1::bigint >> 32)
		   AND l.objid::bigint = ($1::bigint & 4294967295)
		   AND a.pid = $2 AND a.backend_start = $3)`, KernelLockKey, s.pid, s.start).Scan(&held)
	return err == nil && held
}

// Watch checks the lock every interval until ctx ends or Release is called (it then
// returns nil). It returns an error wrapping ErrDatabaseHeld when the lock was lost
// and another kernel holds it now; the caller stops the kernel.
func (l *KernelLock) Watch(ctx context.Context) error {
	t := time.NewTicker(kernelLockCheckInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-l.stop:
			return nil
		case <-t.C:
			if err := l.check(ctx); err != nil {
				return err
			}
		}
	}
}

// check is one Watch step: is the lock still held on the live connection? If the
// connection is gone, take the lock again on a new one. It returns an error only
// when another kernel holds the lock; an unreachable database is logged and retried.
func (l *KernelLock) check(ctx context.Context) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	select {
	case <-l.stop:
		return nil // released: nothing to hold
	default:
	}
	if l.conn != nil && l.holds(ctx) {
		return nil
	}
	if l.conn != nil {
		closeQuietly(ctx, l.conn)
		l.conn = nil
		slog.Warn("kernel lock: the lock connection dropped; taking the lock again", "database", l.cc.Database)
	}
	conn, err := l.take(ctx)
	if errors.Is(err, errOwnOldSession) {
		slog.Warn("kernel lock: this kernel's previous session still holds the lock; retrying once the server ends it",
			"database", l.cc.Database, "session_pid", l.session.pid, "retry_in", kernelLockCheckInterval.String())
		return nil
	}
	if errors.Is(err, ErrDatabaseHeld) {
		slog.Error("kernel lock: lost to another kernel; this kernel stops", "database", l.cc.Database, "err", err)
		return fmt.Errorf("kernel lock lost while the connection was down: %w", err)
	}
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("kernel lock: cannot retake the lock yet; retrying", "database", l.cc.Database,
				"retry_in", kernelLockCheckInterval.String(), "err", err)
		}
		return nil
	}
	l.conn = conn
	slog.Warn("kernel lock: retaken on a new connection", "database", l.cc.Database)
	return nil
}

// holds reports whether this session still holds the lock. A failed query counts as
// not held: the caller reconnects.
func (l *KernelLock) holds(ctx context.Context) bool {
	qctx, cancel := context.WithTimeout(ctx, kernelLockProbeTimeout)
	defer cancel()
	var held bool
	err := l.conn.QueryRow(qctx, `
		SELECT EXISTS (SELECT 1 FROM pg_locks
		 WHERE pid = pg_backend_pid() AND locktype = 'advisory' AND granted AND objsubid = 1
		   AND classid::bigint = ($1::bigint >> 32)
		   AND objid::bigint = ($1::bigint & 4294967295))`, KernelLockKey).Scan(&held)
	return err == nil && held
}

// Release gives the lock up and stops Watch. Safe to call more than once and on nil.
func (l *KernelLock) Release() {
	if l == nil {
		return
	}
	l.stopOnce.Do(func() { close(l.stop) })
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.conn == nil {
		return
	}
	rctx, cancel := context.WithTimeout(l.base, lockReleaseDeadline)
	defer cancel()
	// Unlock first: closing the session also frees the lock, but only once the
	// server has ended the session, which Close does not wait for. An explicit
	// unlock frees it before Release returns, so a kernel started right after
	// this one stops is not refused by this session (CAMBR-DF295).
	_, _ = l.conn.Exec(rctx, `SELECT pg_advisory_unlock($1)`, KernelLockKey) // best effort: Close frees it too
	_ = l.conn.Close(rctx)                                                   // best effort: a closed session holds no advisory lock
	l.conn = nil
}

// closeQuietly closes a connection that is no longer wanted.
func closeQuietly(ctx context.Context, conn *pgx.Conn) {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), lockReleaseDeadline)
	defer cancel()
	_ = conn.Close(cctx) // best effort: a closed session holds no advisory lock
}
