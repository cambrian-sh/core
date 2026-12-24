package app

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"
)

// ENGINE-REQ-70: A kernel shall refuse to start on a database that another
// live kernel holds.
//
// Given a kernel running on database cambrian_db
// When a second kernel starts with the same database
// Then the second kernel stops with an error naming the holder
//
// Real path: the kernel's own boot (bootstrapKernel) twice against one
// scratch database. Each kernel has its own data directory and listener, so
// only the database is shared.
//
// Scenario: ENGINE-REQ-70 Second kernel is refused
// CAMBR-DF210: a second kernel boots on a database another live kernel already uses
func TestPg_ASecondKernelOnTheSameDatabaseIsRefused(t *testing.T) {
	cfg := retrievalScratchConfig(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	first := func() *Kernel {
		t.Helper()
		lis, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		k, err := bootstrapKernel(ctx, cfg, lis, Options{}, nil)
		if err != nil {
			_ = lis.Close()
			t.Fatalf("the first kernel did not boot: %v", err)
		}
		return k
	}()
	t.Cleanup(func() {
		sctx, scancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer scancel()
		first.Shutdown(sctx)
	})

	second := *cfg
	second.Storage.DataDir = t.TempDir() // its own local stores: only the database is shared
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	k2, err := bootstrapKernel(ctx, &second, lis, Options{}, nil)
	if err == nil {
		sctx, scancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer scancel()
		k2.Shutdown(sctx)
		t.Fatalf("a second kernel booted on database %s while the first one holds it", cfg.Database.DBName)
	}
	_ = lis.Close()
	if !strings.Contains(err.Error(), "held by") {
		t.Fatalf("the second kernel stopped without naming the holder: %v", err)
	}
}
