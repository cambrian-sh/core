package app

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/sync/errgroup"

	"github.com/cambrian-sh/core/internal/config"
	"github.com/cambrian-sh/core/internal/infrastructure/postgres"
	"github.com/cambrian-sh/core/internal/migrate"
)

// CAMBR-DF210 (ENGINE-REQ-70, CAMBR-QN40): the kernel holds its database for as
// long as it runs. These tests go through the real boot (bootstrapKernel), the
// real service group (startKernelServices) and the real Shutdown.

func bootOn(ctx context.Context, t *testing.T, cfg *config.Config) *Kernel {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	k, err := bootstrapKernel(ctx, cfg, lis, Options{}, nil)
	if err != nil {
		_ = lis.Close()
		t.Fatalf("boot: %v", err)
	}
	return k
}

func shutdown(k *Kernel) {
	sctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	k.Shutdown(sctx)
}

// adminConn is a plain connection to the kernel's database, standing in for a
// second kernel and for the database administrator.
func adminConn(ctx context.Context, t *testing.T, cfg *config.Config) *pgx.Conn {
	t.Helper()
	cc, err := postgres.KernelConnConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	c, err := pgx.ConnectConfig(ctx, cc)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	return c
}

func kernelLockPID(ctx context.Context, t *testing.T, c *pgx.Conn) int32 {
	t.Helper()
	var pid int32
	err := c.QueryRow(ctx, `
		SELECT l.pid FROM pg_locks l
		WHERE l.locktype = 'advisory' AND l.granted AND l.objsubid = 1
		  AND l.database = (SELECT oid FROM pg_database WHERE datname = current_database())
		  AND l.classid::bigint = ($1::bigint >> 32)
		  AND l.objid::bigint = ($1::bigint & 4294967295)`, migrate.KernelLockKey).Scan(&pid)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return pid
}

// A kernel that shuts down gives the database up: the next kernel boots on it.
func TestPg_KernelLock_ShutdownLetsTheNextKernelBoot(t *testing.T) {
	cfg := retrievalScratchConfig(t)
	ctx := context.Background()
	shutdown(bootOn(ctx, t, cfg))

	if pid := kernelLockPID(ctx, t, adminConn(ctx, t, cfg)); pid != 0 {
		t.Fatalf("after Shutdown backend %d still holds the kernel lock", pid)
	}
	next := *cfg
	next.Storage.DataDir = t.TempDir()
	shutdown(bootOn(ctx, t, &next))
}

// The kernel's lock connection drops and another kernel takes the lock first: the
// running kernel's service group ends with ErrDatabaseHeld, which is what Run
// returns, so the kernel stops.
func TestPg_KernelLock_LostLockStopsTheRunningKernel(t *testing.T) {
	cfg := retrievalScratchConfig(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	k := bootOn(ctx, t, cfg)
	defer shutdown(k)

	admin := adminConn(ctx, t, cfg)
	holder := kernelLockPID(ctx, t, admin)
	if holder == 0 {
		t.Fatal("a booted kernel holds no kernel lock")
	}

	// The other kernel queues for the lock before the drop, so it is granted the
	// lock the moment the running kernel's session ends.
	other := adminConn(ctx, t, cfg)
	if _, err := other.Exec(ctx, `SET application_name = 'cambrian-kernel other-host pid 9'`); err != nil {
		t.Fatal(err)
	}
	var otherPID int32
	if err := other.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&otherPID); err != nil {
		t.Fatal(err)
	}
	queued := make(chan error, 1)
	go func() {
		_, err := other.Exec(ctx, `SELECT pg_advisory_lock($1)`, migrate.KernelLockKey)
		queued <- err
	}()
	deadline := time.Now().Add(15 * time.Second)
	for {
		var waiting bool
		if err := admin.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE pid = $1 AND locktype = 'advisory' AND NOT granted)`,
			otherPID).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the other kernel never queued for the lock")
		}
		time.Sleep(20 * time.Millisecond)
	}

	g, gCtx := errgroup.WithContext(ctx)
	startKernelServices(g, gCtx, k)
	var ok bool
	if err := admin.QueryRow(ctx, `SELECT pg_terminate_backend($1)`, holder).Scan(&ok); err != nil || !ok {
		t.Fatalf("terminate the kernel's lock backend: ok=%v err=%v", ok, err)
	}
	if err := <-queued; err != nil {
		t.Fatalf("the other kernel did not get the lock: %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- g.Wait() }()
	select {
	case err := <-done:
		if !errors.Is(err, migrate.ErrDatabaseHeld) || !strings.Contains(err.Error(), "other-host") {
			t.Fatalf("the kernel's services ended with %v; want ErrDatabaseHeld naming the other kernel", err)
		}
	case <-time.After(60 * time.Second):
		// The serve goroutine ends only when the server stops: stop it so the
		// group can end and the test reports instead of hanging.
		cancel()
		<-k.serving.C()
		k.GRPC.Stop()
		<-done
		t.Fatal("the kernel kept running after another kernel took its database")
	}
}
