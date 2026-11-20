package migrate

import (
	"strings"
	"testing"
)

// 0071_observation_measurement.sql (ADR-0161 D4; ENG-2325): one nullable column,
// not destructive, no index on the partitioned table.
func TestLoadMigrations_Includes0071ObservationMeasurement(t *testing.T) {
	migs, err := loadMigrations(4)
	if err != nil {
		t.Fatalf("loadMigrations: %v", err)
	}
	for _, m := range migs {
		if m.version != 71 {
			continue
		}
		if m.name != "observation_measurement" {
			t.Fatalf("migration 71 is %q", m.name)
		}
		if IsDestructive(m.sql) {
			t.Error("0071 only adds a column: it must not carry the destructive marker")
		}
		if !strings.Contains(m.sql, NotDestructiveMarker+" adds a nullable column") {
			t.Error("0071 must carry the not-destructive marker naming what it adds")
		}
		for _, line := range strings.Split(m.sql, "\n") {
			l := strings.ToUpper(strings.TrimSpace(line))
			if !strings.HasPrefix(l, "--") && (strings.Contains(l, "CREATE INDEX") || strings.Contains(l, "UPDATE ") || strings.Contains(l, "DROP ")) {
				t.Errorf("0071 must only add the column: %q", line)
			}
		}
		return
	}
	t.Fatal("0071_observation_measurement is not embedded")
}

// On a database with observations, 0071 leaves every row with measurement NULL
// (not stated) and is idempotent.
func TestObservationMeasurement0071_ExistingRowsReadNotStated_Pg(t *testing.T) {
	ctx, pool, _ := guardPool(t)
	applyThrough(ctx, t, pool, 70)
	if _, err := pool.Exec(ctx, `INSERT INTO observations (entity_id, predicate, value_type, value_number, occurred_at, source_ref)
		VALUES ('part/p1', 'diameter', 'number', 25.0, now(), 'm71')`); err != nil {
		t.Fatal(err)
	}
	applyThrough(ctx, t, pool, 71)
	if n := count(ctx, t, pool, `SELECT count(*) FROM observations WHERE source_ref = 'm71' AND measurement IS NULL`); n != 1 {
		t.Errorf("existing row with measurement NULL = %d, want 1", n)
	}
	migs, err := loadMigrations(splitTestDim)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range migs {
		if m.version == 71 {
			if _, err := pool.Exec(ctx, m.sql); err != nil {
				t.Fatalf("0071 is not idempotent: %v", err)
			}
		}
	}
}
