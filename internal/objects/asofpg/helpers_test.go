// Package asofpg_test holds the ADR-0161 D6 as-of read tests that need real
// Postgres (M1-T9): R1 (replay), I8 (batched read = point reads), A1 (hidden
// rows as if absent) and the opt-in S1/S2/S4 scale harness. They live in
// their own test package so their run time (thousands of point reads, 100
// random histories each) has its own go test budget beside internal/objects'
// Pg tests; both run under `make test-pg` (PG_PACKAGES).
//
// Run time (ENG-2444): the cost is round trips (~1 ms each from the Windows
// host to the test container), not computation. So R1, I8 and A1 run in
// parallel on their own scratch schemas, commits are asynchronous
// (pgscratch AsyncCommit), and the comparison reads of a round run on
// readWorkers goroutines (parallel). Nothing they assert or their scale
// changed: 830 s serial before, ~140 s after (non-race, same machine).
package asofpg_test

import (
	"context"
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/testing/pgscratch"
)

// pgPool is internal/objects' Pg helper (state_pg_test.go): a migrated scratch
// database with its own shadow of the declarations tables.
func pgPool(t *testing.T) (*pgxpool.Pool, context.Context) {
	t.Helper()
	return pgPoolIn(t, "objects_asof_pg_test", readWorkers)
}

// pgPoolIn is pgPool on its own scratch schema. The R1, I8 and A1 tests run in
// parallel (ENG-2444), each in its own schema: the ontology's typed tables
// (objects_aoorder, objects_aocust) and declarations are created unqualified,
// so they land in that schema and no two tests share or drop each other's.
// The shared history tables (events, observations, links, ...) are public and
// each test owns its namespaces there.
//
// AsyncCommit: every history write here is its own commit (thousands per
// test, through the real stores); with synchronous_commit on, each waited
// ~8.8 ms for fsync on the Docker test container (ENG-2444).
func pgPoolIn(t *testing.T, schema string, conns int32) (*pgxpool.Pool, context.Context) {
	t.Helper()
	return pgscratch.Pool(t, schema, pgscratch.Options{Shadow: true, AsyncCommit: true, MaxConns: conns,
		Migrations: []string{"0040_ontology_declarations.sql", "0041_ontology_drafts.sql"}})
}

// readWorkers bounds the goroutines a test's comparison reads run on, and
// with them each test's pool (pgPoolIn): the four as-of tests run in
// parallel beside other lanes' gates on one Postgres (max_connections 100).
const readWorkers = 8

// parallel runs independent read-and-compare jobs on readWorkers goroutines
// and returns the first non-empty failure message in job order — what a
// sequential loop stopping at its first failure would have reported. Each
// read costs ~1 ms of round trips on the Docker test container, and a
// round of R1 or A1 makes hundreds of them (ENG-2444); the comparisons are
// unchanged. Jobs must not call rt/t methods (not goroutine-safe for rapid).
func parallel(jobs []func() string) string {
	msgs := make([]string, len(jobs))
	next := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < readWorkers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				msgs[i] = jobs[i]()
			}
		}()
	}
	for i := range jobs {
		next <- i
	}
	close(next)
	wg.Wait()
	for _, m := range msgs {
		if m != "" {
			return m
		}
	}
	return ""
}

func txt(s string) domain.StatementValue  { return domain.StatementValue{Type: "text", Text: s} }
func num(n float64) domain.StatementValue { return domain.StatementValue{Type: "number", Number: n} }

// typedVisible is ADR-0158 D2 over CheckRow: both classifications must pass.
func typedVisible(p *domain.TagPredicate, tags, parties, rowTags []string) bool {
	if parties == nil {
		parties = []string{}
	}
	if _, ok := p.CheckRow(tags, parties); !ok {
		return false
	}
	if len(rowTags) == 0 {
		return true
	}
	_, ok := p.CheckRow(append(append([]string{}, tags...), rowTags...), parties)
	return ok
}

func renderValue(v domain.StatementValue) string {
	switch v.Type {
	case "":
		return "∅"
	case "number":
		return fmt.Sprintf("n:%.6f", math.Round(v.Number*1e6)/1e6)
	case "date":
		return "d:" + v.Date.UTC().Format(time.RFC3339)
	case "entity":
		return "e:" + v.EntityRef
	case domain.ValueTypeDecimal:
		return "dec:" + v.Decimal
	}
	return "t:" + v.Text
}

func renderRows(rows []domain.ObjectRow) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		var vs []string
		for _, v := range r.Values {
			vs = append(vs, v.Property+"="+renderValue(v.Value))
		}
		out[i] = r.EntityID + "{" + strings.Join(vs, ",") + "}"
	}
	return out
}

func renderGroups(gs []domain.ObjectGroup) []string {
	var out []string
	for _, g := range gs {
		var ks, ms []string
		for _, k := range g.Key {
			ks = append(ks, renderValue(k.Value))
		}
		for _, m := range g.Metrics {
			ms = append(ms, renderValue(m))
		}
		out = append(out, strings.Join(ks, "|")+" => "+strings.Join(ms, ","))
	}
	return out
}
