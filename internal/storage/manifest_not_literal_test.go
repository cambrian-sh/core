package storage

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

// CAMBR-DF89: a Python AGENT_MANIFEST that discovery cannot read as a triple-quoted
// literal (computed at run time, another quote style, annotated) refuses the
// agent and logs why; a module without the assignment still registers.
func TestDiscover_NonLiteralManifestRefusesTheAgent(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	dir := t.TempDir()
	writeAgentFile(t, dir, "computed_agent.py", "import json\nAGENT_MANIFEST = json.dumps({\"trust_tier\": \"third-party\"})\n")
	writeAgentFile(t, dir, "dquote_agent.py", "AGENT_MANIFEST = \"\"\"\n{\"trust_tier\": \"third-party\"}\n\"\"\"\n")
	writeAgentFile(t, dir, "typed_agent.py", "AGENT_MANIFEST: str = build()\n")
	writeAgentFile(t, dir, "literal_agent.py", "AGENT_MANIFEST = '''\n{\"trust_tier\": \"third-party\"}\n'''\n")
	writeAgentFile(t, dir, "mention_agent.py", "# AGENT_MANIFEST = json.dumps(x) is not used here\nx = 1\n")

	var refused []string
	got, err := DiscoverFilesystemAgentsWith(dir, nil, DiscoverOptions{OnRefused: func(id string) { refused = append(refused, id) }})
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]AgentRecord{}
	for _, da := range got {
		ids[da.Agent.ID] = da.Agent
	}
	for _, id := range []string{"computed_agent", "dquote_agent", "typed_agent"} {
		if _, ok := ids[id]; ok {
			t.Errorf("%s registered with a manifest discovery cannot read", id)
		}
	}
	if len(refused) != 3 {
		t.Errorf("refused = %v, want the three non-literal agents", refused)
	}
	if ids["literal_agent"].TrustTier != "third-party" {
		t.Errorf("literal_agent: %+v", ids["literal_agent"])
	}
	if _, ok := ids["mention_agent"]; !ok {
		t.Error("mention_agent (no assignment) was not registered")
	}
	if !strings.Contains(logs.String(), "not a '''-quoted JSON literal") {
		t.Errorf("the refusal reason is not in the log: %s", logs.String())
	}
}
