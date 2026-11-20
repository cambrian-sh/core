package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cambrian-sh/core/internal/config"
)

// ENG-2355 (ADR-0163 D7): the execution.rules block has its defaults, a file
// layer overrides them, 0 falls back to the default, and negative bounds are
// refused.
func TestRulesBudgets_DefaultsOverrideAndBounds(t *testing.T) {
	def := config.DefaultConfig().Execution.Rules
	if def.MaxEstimatedCost != 1_000_000 || def.MaxCost != 1_000_000 || def.InterruptCheckFrequency != 100 ||
		def.EvaluationTimeoutMs != 2000 || def.MaxInputs != 32 || def.MaxWindowPoints != 10_000 ||
		def.MaxFanOut != 1_000 || def.MaxTextLength != 4_096 || def.MaxEvaluationsPerMinute != 600 {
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
	if r := load(t, `{`+base+`}`).Execution.Rules; r != def {
		t.Errorf("a config that does not mention the block must load the defaults: %+v", r)
	}
	r := load(t, `{"schema_version":4,`+base+`,"execution":{"rules":{"max_fan_out":100,"evaluation_timeout_ms":50,"max_cost":0}}}`).Execution.Rules
	if r.MaxFanOut != 100 || r.EvaluationTimeoutMs != 50 || r.MaxInputs != 32 {
		t.Errorf("overrides not honoured, or other defaults lost: %+v", r)
	}
	if w := r.WithDefaults(); w.MaxCost != 1_000_000 || w.MaxFanOut != 100 {
		t.Errorf("WithDefaults: %+v", w)
	}
	if w := (config.RulesConfig{}).WithDefaults(); w != def {
		t.Errorf("an empty block with defaults = %+v, want %+v", w, def)
	}
	bad := config.DefaultConfig()
	bad.Execution.Rules.MaxFanOut = -1
	if e := bad.Validate(); e == nil || !strings.Contains(e.Error(), "rules:") {
		t.Errorf("a negative rule bound must be refused, got %v", e)
	}
}
