package ontology

import (
	"testing"

	"go.uber.org/goleak"
)

// TestMain fails the package when any test leaves a goroutine behind
// (AGENTS.md §3.3: every background worker package carries a goleak TestMain —
// here the drafts reconcile loop, Drafts.Start/Stop, and the object-table
// rebuild job, Rebuilder.Start/Stop, ENG-1114).
func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}
