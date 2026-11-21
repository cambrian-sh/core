package pgscratch

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
)

// UniqueDatabaseName returns a database (or role) name for a test that creates its own extra
// database on PG_TEST_DSN's server: prefix_<pid>_<12 random hex>. Every test that runs
// CREATE DATABASE uses it (ENG-2581), except internal/migrate's own tests: pgscratch
// imports that package, so they keep their pid-qualified names.
//
// Why not time.Now().UnixNano(): Windows' wall clock is coarse, so two test processes
// running the same test at once (two lanes' commit gates, each on its own gate database
// but the same server) picked the same name. The loser failed on pg_database's unique
// index and its cleanup could DROP ... WITH (FORCE) the winner's database. The pid keeps
// concurrent processes apart; the random part keeps parallel calls inside one process
// apart. The result stays far below Postgres' 63-byte identifier limit for the prefixes
// in use, leaving room for suffixes such as "_restore_drill".
func UniqueDatabaseName(prefix string) string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand does not fail on supported platforms; a panic beats a colliding name.
		panic(fmt.Sprintf("pgscratch: random database name: %v", err))
	}
	return fmt.Sprintf("%s_%d_%s", prefix, os.Getpid(), hex.EncodeToString(b[:]))
}
