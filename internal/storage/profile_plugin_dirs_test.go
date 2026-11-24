package storage

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// ADR-0075 Amendment A2/A3 (ENG-2832): profiles in a plugin-contributed folder
// are discovered after <agentsDir>/profiles, run on the kernel's runtime and
// are launched by their absolute path; every profile agent is told the skill
// folders. A name already taken is skipped with an ERROR naming the file that
// holds it.
func TestDiscover_PluginProfileFolders(t *testing.T) {
	agentsDir := writeProfileTree(t) // core profiles alpha, beta (+ broken, chat_agent)
	pluginDir := t.TempDir()
	write := func(name string) string {
		t.Helper()
		p := filepath.Join(pluginDir, name+".yaml")
		if err := os.WriteFile(p, []byte(strings.ReplaceAll(testProfile, "%s", name)), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	gammaPath := write("gamma")
	write("alpha") // collides with the core profile
	missing := filepath.Join(t.TempDir(), "gone")
	skillDirs := []string{"/k/skills", "/p/skills"}

	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(prev)

	// The predicate names gamma: a plugin profile still must not become system.
	isSystem := func(id string) bool { return id == "gamma" }
	got, err := DiscoverFilesystemAgentsWith(agentsDir, isSystem, DiscoverOptions{
		SkillTools:  map[string][]string{"s1": {"mcp:filesystem/read_file"}},
		ProfileDirs: []string{pluginDir, missing},
		SkillDirs:   skillDirs,
	})
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]DiscoveredAgent{}
	for _, da := range got {
		byID[da.Agent.ID] = da
	}
	gamma, ok := byID["gamma"]
	if !ok {
		t.Fatal("the plugin folder's profile was not discovered")
	}
	wantGamma := []string{"--profile", gammaPath, "--agent-id", "gamma", "--skills-dir", "/k/skills", "--skills-dir", "/p/skills"}
	if !slices.Equal(gamma.Agent.LaunchArgs, wantGamma) {
		t.Fatalf("plugin profile launch args = %v, want %v", gamma.Agent.LaunchArgs, wantGamma)
	}
	if gamma.Agent.ExecPath != ProfileRuntimeFile || gamma.Agent.Dir != filepath.ToSlash(agentsDir) || gamma.Agent.Profile != "gamma" {
		t.Fatalf("a plugin profile must run on the kernel's runtime: %+v", gamma.Agent)
	}
	if gamma.Agent.System {
		t.Fatal("a plugin profile was granted system status")
	}
	if !slices.Equal(gamma.Manifest.ToolAllowlist, []string{"mcp:filesystem/read_*"}) {
		t.Fatalf("plugin profile allowlist = %v", gamma.Manifest.ToolAllowlist)
	}
	alpha := byID["alpha"]
	wantAlpha := []string{"--profile", "alpha", "--agent-id", "alpha", "--skills-dir", "/k/skills", "--skills-dir", "/p/skills"}
	if !slices.Equal(alpha.Agent.LaunchArgs, wantAlpha) {
		t.Fatalf("core profile launch args = %v, want %v (by name, plus the skill folders)", alpha.Agent.LaunchArgs, wantAlpha)
	}
	if filepath.Dir(filepath.FromSlash(alpha.Agent.Dir)) == pluginDir {
		t.Fatal("the plugin's alpha replaced the core profile")
	}
	if !strings.Contains(logs.String(), "already an agent id") || !strings.Contains(logs.String(), filepath.Join(pluginDir, "alpha.yaml")) {
		t.Fatalf("a colliding plugin profile must be a loud error naming its file; got:\n%s", logs.String())
	}
	if !strings.Contains(logs.String(), "contributed profile folder is missing") {
		t.Fatalf("a missing contributed folder must be logged; got:\n%s", logs.String())
	}
}

// Without contributed folders or skill folders the launch is what it always was.
func TestDiscover_NoPluginFoldersKeepsTheLaunch(t *testing.T) {
	got, err := DiscoverFilesystemAgentsWith(writeProfileTree(t), nil, DiscoverOptions{
		SkillTools: map[string][]string{"s1": {"mcp:filesystem/read_file"}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, da := range got {
		if da.Agent.ID == "alpha" && !slices.Equal(da.Agent.LaunchArgs, []string{"--profile", "alpha", "--agent-id", "alpha"}) {
			t.Fatalf("launch args = %v", da.Agent.LaunchArgs)
		}
	}
}

// Launch arguments follow the deployment, not the profile text: a changed
// skill folder reaches the stored record although the source hash is the same,
// and does not make the agent provisional again.
func TestUpsert_RefreshesLaunchArgsWithUnchangedSource(t *testing.T) {
	a, err := NewBBoltAdapterNoScan(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	rec := AgentRecord{ID: "p", ExecPath: ProfileRuntimeFile, SourceHash: "h1", Profile: "p",
		LaunchArgs: []string{"--profile", "p", "--agent-id", "p"}, TrustTier: "first-party"}
	if err := a.UpsertDiscoveredAgent(DiscoveredAgent{Agent: rec}); err != nil {
		t.Fatal(err)
	}
	if err := a.SetProvisional("p", false); err != nil {
		t.Fatal(err)
	}
	rec.LaunchArgs = append(rec.LaunchArgs, "--skills-dir", "/k/skills")
	if err := a.UpsertDiscoveredAgent(DiscoveredAgent{Agent: rec}); err != nil {
		t.Fatal(err)
	}
	got, err := a.GetAgentRecord("p")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.LaunchArgs, rec.LaunchArgs) {
		t.Fatalf("launch args not refreshed: %v", got.LaunchArgs)
	}
	if got.Provisional {
		t.Fatal("a launch-argument change made the agent provisional")
	}
}
