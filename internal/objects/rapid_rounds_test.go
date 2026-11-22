package objects_test

import (
	"flag"
	"os"
	"strconv"
	"testing"

	"pgregory.net/rapid"
)

// rapidRounds is how many random rounds each rapid property in this package
// runs, on any machine (ENG-2650). 100 is what an idle run did before: rapid's
// default -rapid.checks, every property reaching it ("[rapid] OK, passed 100
// tests"). An explicit -rapid.checks on the command line still wins, for a
// deeper local hunt.
const rapidRounds = 100

func TestMain(m *testing.M) {
	flag.Parse()
	explicit := false
	flag.Visit(func(f *flag.Flag) { explicit = explicit || f.Name == "rapid.checks" })
	if !explicit {
		if err := flag.Set("rapid.checks", strconv.Itoa(rapidRounds)); err != nil {
			panic(err) // rapid registers the flag in its init: absent only if rapid changed
		}
	}
	os.Exit(m.Run())
}

// checkRounds is rapid.Check that always runs rapidRounds rounds. rapid.Check
// stops early once the time left before the test binary's -timeout is under
// five of its mean rounds (rapid v1.2.0 findBug), so on a busy machine the
// Postgres properties ran fewer rounds than on an idle one, once too few for a
// differential to compare anything. rapid reads that deadline only from a
// *testing.T, so handing it the test under another type turns the early exit
// off; a slow run now meets the -timeout instead of passing with fewer checks.
func checkRounds(t *testing.T, prop func(*rapid.T)) {
	t.Helper()
	rapid.Check(noDeadline{t}, prop)
}

// noDeadline is a *testing.T that rapid does not recognise as one (see
// checkRounds).
type noDeadline struct{ *testing.T }

// checkRounds runs exactly rapidRounds rounds of a passing property.
func TestCheckRounds_RunsTheFixedCount(t *testing.T) {
	if testing.Short() {
		t.Skip("-short divides rapid's checks by five")
	}
	n := 0
	checkRounds(t, func(rt *rapid.T) {
		_ = rapid.IntRange(0, 9).Draw(rt, "x")
		n++
	})
	if n != rapidRounds {
		t.Fatalf("checkRounds ran %d rounds, want %d", n, rapidRounds)
	}
}
