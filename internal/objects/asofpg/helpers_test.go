// Package asofpg_test holds the ADR-0161 D6 as-of read tests that need real
// Postgres (M1-T9): R1 (replay), I8 (batched read = point reads), A1 (hidden
// rows as if absent) and the opt-in S1/S2/S4 scale harness. They live in
// their own test package so their run time (minutes: thousands of point
// reads, 100 random histories each) has its own go test budget beside
// internal/objects' Pg tests; both run under `make test-pg` (PG_PACKAGES).
package asofpg_test

import (
	"context"
	"fmt"
	"math"
	"strings"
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
	return pgscratch.Pool(t, "objects_asof_pg_test", pgscratch.Options{Shadow: true,
		Migrations: []string{"0040_ontology_declarations.sql", "0041_ontology_drafts.sql"}})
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
