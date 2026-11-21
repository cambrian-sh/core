package pgscratch

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

// Two processes of the same test, or parallel calls in one, must never share a name
// (ENG-2581: UnixNano-only names collided under two concurrent commit gates).
func TestUniqueDatabaseName_DistinctPidQualifiedAndShort(t *testing.T) {
	const prefix = "cambrian_backup_cli_e2e"
	seen := map[string]bool{}
	for i := 0; i < 10000; i++ {
		n := UniqueDatabaseName(prefix)
		if seen[n] {
			t.Fatalf("name %q returned twice", n)
		}
		seen[n] = true
	}
	n := UniqueDatabaseName(prefix)
	if want := fmt.Sprintf("%s_%d_", prefix, os.Getpid()); !strings.HasPrefix(n, want) {
		t.Fatalf("name %q does not start with %q", n, want)
	}
	if l := len(n + "_restore_drill"); l > 63 {
		t.Fatalf("name %q plus a drill suffix is %d bytes, over Postgres' 63-byte limit", n, l)
	}
}
