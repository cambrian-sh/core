package migrate

import (
	"bytes"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/objects"
)

// ADR-0147 D17 step 2 (ENG-2475) on a database holding typed rows written
// before it: 0079 fills every row's identity parts from its source_ref
// (pre-0078 rows, rows whose writer gave no clocks, the post-0078 trigger's
// rows) and the retirement tables' too; 0080 drops source_ref; afterwards every
// row's identity rendered from its parts — in SQL (objects.SourceRefSQL) and
// in Go (domain.TypedRowIdentityOf) — is exactly the ref it was written with,
// retirements still find their rows, and the unique identity indexes refuse a
// replay of a pre-D17 row written the D17 way (key only).
func TestTypedRowIdentity0079_0080_FillVerifySwitch_Pg(t *testing.T) {
	ctx, pool, _ := guardPool(t)
	applyThrough(ctx, t, pool, 77)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	digest := strings.Repeat("ab", 32)
	type seed struct{ entity, ref string }
	seeds := []seed{
		{"e/1", "x:K1:e:p@r3#" + digest}, // current form: a SHA-256 source revision
		{"e/2", "x:K2:e:p@r2"},           // legacy @r<n>
		{"e/3", "x:K3:e:p@r4#chg-42"},    // a change-log id: stays text
		{"e/4", "direct-ref"},            // a direct writer's ref
		{"e/5", "a@rb:e:p@r1#" + digest}, // "@r" inside the base: the LAST one qualifies
		{"e/6", "x:K6:e:p@r007"},         // non-canonical revision: a whole base
		{"e/7", ""},                      // no identity at all
	}
	for _, s := range seeds {
		// Written by a writer that gave the ref but no clocks: 0079 fills them.
		exec(`INSERT INTO observations (entity_id, predicate, value_type, value_number, occurred_at, source_ref)
			VALUES ($1, 'p', 'number', 1, '2026-03-05T10:00:00Z', $2)`, s.entity, s.ref)
	}
	exec(`INSERT INTO events (id, event_type, occurred_at, source_ref) VALUES
		('evt-1', 'shipped', '2026-03-05T10:00:00Z', 'x:K1@r3#` + digest + `'),
		('evt-2', 'shipped', '2026-03-05T10:00:00Z', '')`)
	retired := seeds[0].ref
	exec(`INSERT INTO typed_row_retirements (source_ref, reason, retired_by) VALUES ($1, 'superseded', 'mapping_revision:4')`, retired)
	exec(`INSERT INTO typed_row_retirement_log (source_ref, kind, reason, retired_by) VALUES ($1, 'retire', 'superseded', 'mapping_revision:4')`, retired)

	applyThrough(ctx, t, pool, 78)
	// Written after 0078 with its clocks: the trigger splits it.
	post := "x:K8:e:p@r7#" + digest
	exec(`INSERT INTO observations (entity_id, predicate, value_type, value_number, occurred_at, source_ref, mapping_revision, source_revision)
		VALUES ('e/8', 'p', 'number', 1, '2026-03-05T10:00:00Z', $1, 7, $2)`, post, digest)
	seeds = append(seeds, seed{"e/8", post})

	applyThrough(ctx, t, pool, 80)

	for _, table := range []string{"observations", "events", "typed_row_retirements", "typed_row_retirement_log"} {
		if n := count(ctx, t, pool, `SELECT count(*) FROM information_schema.columns
			WHERE table_schema = current_schema() AND table_name = $1 AND column_name = 'source_ref'`, table); n != 0 {
			t.Errorf("%s still has source_ref after 0080", table)
		}
	}
	for _, s := range seeds {
		var base, sqlRef string
		var rev *int32
		var key []byte
		var text *string
		if err := pool.QueryRow(ctx, `SELECT base_ref, mapping_revision, source_revision_key, source_revision, `+
			objects.SourceRefSQL("o")+` FROM observations o WHERE entity_id = $1`, s.entity).
			Scan(&base, &rev, &key, &text, &sqlRef); err != nil {
			t.Fatalf("%s: %v", s.entity, err)
		}
		if got := domain.TypedRowIdentityOf(base, rev, key, text).SourceRef(); got != s.ref {
			t.Errorf("%s: Go rendering = %q, want %q", s.entity, got, s.ref)
		}
		if sqlRef != s.ref {
			t.Errorf("%s: SQL rendering = %q, want %q", s.entity, sqlRef, s.ref)
		}
		want := domain.SplitTypedRowRef(s.ref)
		if base != want.BaseRef || !bytes.Equal(key, want.SourceRevisionKey) {
			t.Errorf("%s: parts (%q, %x) want (%q, %x)", s.entity, base, key, want.BaseRef, want.SourceRevisionKey)
		}
		gotRev := 0
		if rev != nil {
			gotRev = int(*rev)
		}
		if gotRev != want.MappingRevision {
			t.Errorf("%s: mapping_revision %d, want %d (filled from the ref)", s.entity, gotRev, want.MappingRevision)
		}
	}
	var evRef string
	if err := pool.QueryRow(ctx, `SELECT `+objects.SourceRefSQL("e")+` FROM events e WHERE id = 'evt-1'`).Scan(&evRef); err != nil {
		t.Fatal(err)
	}
	if evRef != "x:K1@r3#"+digest {
		t.Errorf("event rendering = %q", evRef)
	}

	// The retirement still finds its row, through the parts.
	if n := count(ctx, t, pool, `SELECT count(*) FROM observations o WHERE o.entity_id = 'e/1'`+objects.NotRetired("o")); n != 0 {
		t.Error("the retired row counts after 0080: the retirement no longer matches it")
	}
	if n := count(ctx, t, pool, `SELECT count(*) FROM observations o WHERE o.entity_id = 'e/3'`+objects.NotRetired("o")); n != 1 {
		t.Error("an unretired row stopped counting after 0080")
	}
	if n := count(ctx, t, pool, `SELECT count(*) FROM observations o WHERE o.entity_id = 'e/1'`+
		objects.NotRetiredAt("o", "now()")); n != 0 {
		t.Error("the retirement log no longer matches the retired row after 0080")
	}
	var rbase string
	var rkey []byte
	if err := pool.QueryRow(ctx, `SELECT base_ref, source_revision_key FROM typed_row_retirements`).Scan(&rbase, &rkey); err != nil {
		t.Fatal(err)
	}
	if rbase != "x:K1:e:p" || hex.EncodeToString(rkey) != digest {
		t.Errorf("retirement parts = (%q, %x)", rbase, rkey)
	}

	// e/1 was written before D17 (hex text beside its key once 0068's fill
	// ran; here the writer gave none). A replay written the D17 way — key
	// only, no text — is the same identity: the unique index refuses it.
	key, _ := hex.DecodeString(digest)
	tag, err := pool.Exec(ctx, `INSERT INTO observations (entity_id, predicate, value_type, value_number, occurred_at,
			base_ref, mapping_revision, source_revision_key)
		VALUES ('e/1', 'p', 'number', 2, '2026-03-05T10:00:00Z', 'x:K1:e:p', 3, $1)
		ON CONFLICT `+objects.IdentityConflictTarget(true)+` DO NOTHING`, key)
	if err != nil {
		t.Fatalf("insert through the D17 conflict target: %v", err)
	}
	if tag.RowsAffected() != 0 {
		t.Error("a replay of a pre-D17 row was inserted beside it")
	}
	// And one carrying the old hex text beside the key is the same identity too.
	if _, err := pool.Exec(ctx, `INSERT INTO observations (entity_id, predicate, value_type, value_number, occurred_at,
			base_ref, mapping_revision, source_revision_key, source_revision)
		VALUES ('e/1', 'p', 'number', 2, '2026-03-05T10:00:00Z', 'x:K1:e:p', 3, $1, $2)`, key, digest); err == nil {
		t.Error("a second row of one identity (hex text beside the key) was accepted")
	}
}

// 0079 refuses — nothing written — while a row's stored clocks contradict its
// ref: dropping source_ref would change that row's identity.
func TestTypedRowIdentity0079_RefusesAContradictingRow_Pg(t *testing.T) {
	ctx, pool, _ := guardPool(t)
	applyThrough(ctx, t, pool, 78)
	// A ref that is not revision-qualified with a revision clock: rendered
	// from its parts it would read "direct@r5".
	if _, err := pool.Exec(ctx, `INSERT INTO observations (entity_id, predicate, value_type, value_number, occurred_at, source_ref, mapping_revision)
		VALUES ('e/1', 'p', 'number', 1, '2026-03-05T10:00:00Z', 'direct', 5)`); err != nil {
		t.Fatal(err)
	}
	migs, err := loadMigrations(splitTestDim)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range migs {
		if m.version != 79 {
			continue
		}
		err := applyMigration(ctx, pool, m)
		if err == nil || !strings.Contains(err.Error(), "contradict their source_ref") || !strings.Contains(err.Error(), "direct") {
			t.Fatalf("0079 over a contradicting row = %v, want the refusal naming it", err)
		}
		if n := count(ctx, t, pool, `SELECT count(*) FROM schema_migrations WHERE version = 79`); n != 0 {
			t.Error("0079 was recorded as applied after refusing")
		}
		if n := count(ctx, t, pool, `SELECT count(*) FROM information_schema.columns
			WHERE table_schema = current_schema() AND table_name = 'typed_row_retirements' AND column_name = 'source_revision_text'`); n != 0 {
			t.Error("the refused 0079 left schema changes behind")
		}
		return
	}
	t.Fatal("0079 is not embedded")
}
