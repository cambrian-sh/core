package config_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/cambrian-sh/core/internal/config"
)

// ENG-2358 (ADR-0164 D4): the execution.methods block has its defaults, a file
// layer overrides them, 0 falls back to the default, and negative bounds are
// refused. A config that never mentions the block loads unchanged (no schema
// migration: a new block with defaults, like execution.rules).
func TestMethodsConfig_DefaultsOverrideAndBounds(t *testing.T) {
	def := config.DefaultConfig().Execution.Methods
	if def.CPUTimeSec != 300 || def.WallClockSec != 600 || def.MemoryMB != 2048 || def.MaxProcesses != 8 ||
		def.MaxTasks != 64 || def.ScratchMB != 1024 || def.MaxConcurrent != 2 || def.MaxQueued != 64 ||
		def.MaxInputFiles != 32 || def.MaxInputBytes != 256<<20 || def.MaxOutputBytes != 8<<20 || def.WorkRoot != "" ||
		def.MaxArtifactBytes != 100<<20 || def.WorkerBatchWallClockSec != 60 || def.WorkerIdleSec != 600 {
		t.Fatalf("defaults = %+v", def)
	}
	load := func(t *testing.T, body string) *config.Config {
		t.Helper()
		path := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.LoadConfig(path)
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	base := `"database":{"host":"localhost","port":"5432","user":"u","password":"p","dbname":"d"},"server":{"port":"50051"}`
	if m := load(t, `{`+base+`}`).Execution.Methods; !reflect.DeepEqual(m, def) {
		t.Errorf("a config that does not mention the block must load the defaults: %+v", m)
	}
	m := load(t, `{"schema_version":4,`+base+`,"execution":{"methods":{"memory_mb":512,"max_concurrent":4,"cpu_time_sec":0}}}`).Execution.Methods
	if m.MemoryMB != 512 || m.MaxConcurrent != 4 || m.WallClockSec != 600 {
		t.Errorf("overrides not honoured, or other defaults lost: %+v", m)
	}
	w := m.WithDefaults()
	if w.CPUTimeSec != 300 || w.MemoryMB != 512 || w.WorkRoot == "" || w.CPUTime() != 300*time.Second || w.WallClock() != 600*time.Second {
		t.Errorf("WithDefaults: %+v", w)
	}
	if e := (config.MethodsConfig{}).WithDefaults(); e.MaxQueued != 64 || e.MaxInputBytes != 256<<20 ||
		e.WorkerBatchWallClock() != time.Minute || e.WorkerIdle() != 10*time.Minute || e.MaxArtifactBytes != 100<<20 {
		t.Errorf("an empty block with defaults = %+v", e)
	}
	for _, mut := range []func(*config.MethodsConfig){
		func(m *config.MethodsConfig) { m.MemoryMB = -1 },
		func(m *config.MethodsConfig) { m.MaxQueued = -1 },
		func(m *config.MethodsConfig) { m.MaxConcurrent = 1000 },
		func(m *config.MethodsConfig) { m.WorkerIdleSec = -1 },
		func(m *config.MethodsConfig) { m.ModulePaths = []string{"relative/methods"} },
	} {
		bad := config.DefaultConfig()
		mut(&bad.Execution.Methods)
		if e := bad.Validate(); e == nil || !strings.Contains(e.Error(), "methods:") {
			t.Errorf("an out-of-range methods bound must be refused, got %v", e)
		}
	}
}

// ENG-2586: execution.methods.module_paths loads as given and an absolute folder
// passes validation.
func TestMethodsConfig_ModulePathsLoadAndValidate(t *testing.T) {
	abs := filepath.Join(t.TempDir(), "python")
	body, err := json.Marshal(map[string]any{"schema_version": 4,
		"database":  map[string]string{"host": "localhost", "port": "5432", "user": "u", "password": "p", "dbname": "d"},
		"server":    map[string]string{"port": "50051"},
		"execution": map[string]any{"methods": map[string]any{"module_paths": []string{abs}}}})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Execution.Methods.ModulePaths; len(got) != 1 || got[0] != abs {
		t.Fatalf("module_paths = %v, want [%s]", got, abs)
	}
	if e := cfg.Validate(); e != nil {
		t.Fatalf("an absolute module path must validate: %v", e)
	}
}
