package config

import (
	"strings"
	"testing"
)

// ENG-3423: execution.llm.replay is off by default, takes off, record or replay,
// and needs a directory when on.
func TestLLMReplayConfig(t *testing.T) {
	if got := DefaultConfig().Execution.LLM.Replay.Active(); got != "" {
		t.Errorf("default replay mode = %q, want off", got)
	}
	for _, c := range []struct {
		cfg  LLMReplayConfig
		want string
	}{
		{LLMReplayConfig{}, ""},
		{LLMReplayConfig{Mode: "off"}, ""},
		{LLMReplayConfig{Mode: "record", Dir: "/runs/r1"}, ""},
		{LLMReplayConfig{Mode: " Replay ", Dir: "/runs/r1"}, ""},
		{LLMReplayConfig{Mode: "record"}, "dir is required"},
		{LLMReplayConfig{Mode: "rewind", Dir: "/x"}, "must be off, record or replay"},
	} {
		errs := strings.Join(c.cfg.validate(), "; ")
		if (c.want == "") != (errs == "") || (c.want != "" && !strings.Contains(errs, c.want)) {
			t.Errorf("%+v: errors %q, want %q", c.cfg, errs, c.want)
		}
	}
	if (LLMReplayConfig{Mode: " Replay "}).Active() != "replay" {
		t.Error("the mode is read case- and space-insensitively")
	}
}
