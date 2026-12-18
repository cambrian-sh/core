package config

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// ENGINE-REQ-71: Loading an older configuration file shall migrate it in
// memory and never rewrite the operator's file.
//
// Given a configuration file of schema version 3
// When the kernel starts
// Then it runs with the migrated settings and the file's bytes are unchanged
//
// Real path: LoadConfigWithStore, the loader the kernel's boot calls
// (app.Run), over an operator's file at schema version 3 that still uses
// the legacy routing keys (execution.routing) which load as execution.lane.
//
// Scenario: ENGINE-REQ-71 Old config loads, file unchanged
func TestLoadConfig_SchemaV3FileRunsMigratedAndKeepsItsBytes(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	original := []byte(`{"schema_version": 3,
  "database": {"host": "localhost", "user": "u", "password": "p", "dbname": "cambrian_db"},
  "execution": {"routing": {"bypass_selection": true, "single_agent_id": "uc-personal-assistant"}}
}
`)
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	cfg, _, err := LoadConfigWithStore(path, nil)
	if err != nil {
		t.Fatalf("load a schema v3 file: %v", err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("the migrated settings do not validate: %v", err)
	}
	if !cfg.Execution.Lane.IsSingleAgent() || cfg.Execution.Lane.SingleAgent.AgentID != "uc-personal-assistant" {
		t.Fatalf("the kernel does not run with the migrated settings: lane = %+v", cfg.Execution.Lane)
	}

	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, original) {
		t.Fatalf("loading rewrote the operator's file:\n%s", after)
	}
	if st, err := os.Stat(path); err != nil || !st.ModTime().Equal(before.ModTime()) {
		t.Fatalf("loading touched the operator's file: %v", err)
	}
}
