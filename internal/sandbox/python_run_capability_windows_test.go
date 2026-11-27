//go:build windows

package sandbox

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// ENG-3074: a sandboxed Python run holds its own runtime capability
// (RuntimePythonRun), never the agents'. An agent launch grants the agents'
// read paths inside the hidden kernel directory (agents/, prompts/, skills/) to
// the agents' capability; a run holding that capability could read them, its
// hide_state check named them, and every method run on a kernel that had booted
// an agent was refused.

// pythonRunSpec is a Python run's spec on the fixture: no agent read path, only
// what the caller binds, at the Python runs' capability unless rc says other.
func (f acFixture) pythonRunSpec(t *testing.T, rc RuntimeCapability, binds ...Bind) (*Policy, Spec) {
	t.Helper()
	p := agentPolicy(t, filepath.Join(f.root, "kernel"), f.configs)
	s := agentSpec(p, TierFirstParty, "", binds...)
	s.ServerID = "pyrun-method-0000aaaa"
	s.Agent.Identity = s.ServerID
	s.Agent.RuntimeCapability = rc
	return p, s
}

// grantAgentReadPaths boots an agent's container on the fixture, which grants
// the agents' capability on the kernel directory's agents/ (as the agent
// manager's RuntimeReadPaths are granted on every agent boot).
func (f acFixture) grantAgentReadPaths(t *testing.T) {
	t.Helper()
	p, spec := f.spec(t, TierFirstParty, "chat_agent")
	ac, pl := appContainerFor(p, spec, spec.tierPolicy(p), true)
	if !pl.ok {
		t.Fatalf("agent appcontainer unusable: %s", pl.why)
	}
	defer ac.close()
	if !mustCanRead(t, ac.token, f.codeFile) {
		t.Fatal("the agent cannot read its own read path")
	}
	if len(pl.readable) != 0 {
		t.Fatalf("agent hide_state missing: %v", pl.readable)
	}
}

func TestAppContainerPythonRunCannotReadTheAgentsReadPaths(t *testing.T) {
	f := newACFixture(t)
	f.grantAgentReadPaths(t)

	p, spec := f.pythonRunSpec(t, RuntimePythonRun)
	ac, pl := appContainerFor(p, spec, spec.tierPolicy(p), true)
	if !pl.ok {
		t.Fatalf("python run appcontainer unusable: %s", pl.why)
	}
	defer ac.close()
	if len(pl.readable) != 0 {
		t.Fatalf("python run hide_state missing after an agent boot: %v", pl.readable)
	}
	for _, path := range []string{f.code, f.codeFile, f.configDB} {
		if mustCanRead(t, ac.token, path) {
			t.Fatalf("python run can read %s", path)
		}
	}
}

// The control: the same run at the agents' capability is the ENG-3074 failure
// (the agent read path is named readable), so the test above proves the fix.
func TestAppContainerPythonRunAtTheAgentsCapabilityReadsTheAgentsReadPaths(t *testing.T) {
	f := newACFixture(t)
	f.grantAgentReadPaths(t)

	p, spec := f.pythonRunSpec(t, RuntimeAgents)
	ac, pl := appContainerFor(p, spec, spec.tierPolicy(p), true)
	if !pl.ok {
		t.Fatalf("appcontainer unusable: %s", pl.why)
	}
	defer ac.close()
	if !slices.Contains(pl.readable, f.code) {
		t.Fatalf("readable = %v, want it to name %s", pl.readable, f.code)
	}
}

// A generation pre-granted to the Python runs' capability is read through
// inheritance and not walked (Granted); one pre-granted only to the agents'
// (built before ENG-3074) is granted by the walk and read too.
func TestAppContainerPythonRunReadsItsGeneration(t *testing.T) {
	f := newACFixture(t)
	mk := func(name string, grant func(string) error) (gen, inherited, protected string) {
		gen = filepath.Join(f.root, "runtime", "python", "base", name)
		if err := os.MkdirAll(gen, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := grant(gen); err != nil {
			t.Fatalf("pre-grant %s: %v", name, err)
		}
		inherited = filepath.Join(gen, "Lib", "site.py")
		protected = filepath.Join(gen, "Lib", "site-packages", "hardlinked", "__init__.py")
		for _, p := range []string{inherited, protected} {
			if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		setProtectedOwnerOnly(t, protected)
		return gen, inherited, protected
	}
	newGen, newInherited, newProtected := mk("0123456789abcdef", GrantPythonRunRuntimeRead)
	oldGen, oldInherited, oldProtected := mk("fedcba9876543210", GrantAgentRuntimeRead)

	p, spec := f.pythonRunSpec(t, RuntimePythonRun, Bind{Path: newGen, Granted: true}, Bind{Path: oldGen})
	ac, pl := appContainerFor(p, spec, spec.tierPolicy(p), true)
	if !pl.ok {
		t.Fatalf("appcontainer unusable: %s", pl.why)
	}
	defer ac.close()
	if !mustCanRead(t, ac.token, newInherited) {
		t.Fatal("a pre-granted generation's file did not inherit the Python runs' ACE")
	}
	if mustCanRead(t, ac.token, newProtected) {
		t.Fatal("a Granted bind was walked")
	}
	if !mustCanRead(t, ac.token, oldInherited) || !mustCanRead(t, ac.token, oldProtected) {
		t.Fatal("an older generation was not granted to the Python runs by the walk")
	}
}
