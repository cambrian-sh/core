package migrate

import (
	"context"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/objects"
)

// ADR-0147 D17 step 3 (ENG-2476) on a database holding evidence-id text written
// before it: 0081 checks every stored id and fills the digest keys, 0082 turns
// evidence.id and every evidence-id column into uuid — core's columns, a plugin
// lane's foreign-key column (a table core does not name, with a view over it) —
// and afterwards every id renders back exactly as written, the digests render
// back exactly, foreign keys and the view are in place, and the text columns
// that hold evidence ids (retired_by, conformance evidence_id) still compare.
func TestEvidenceIDStorage0081_0082_ConvertsEveryHolder_Pg(t *testing.T) {
	ctx, pool, _ := guardPool(t)
	applyThrough(ctx, t, pool, 80)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	const (
		ev1  = "ev_0b6f2c1e-1d2a-4c3b-9e8f-7a6b5c4d3e2f" // a delivery, digest hash + digest revision
		ev2  = "ev_1c7a3d2f-2e3b-4d4c-8f9a-8b7c6d5e4f3a" // revises ev1, change-id revision, test hash
		ev3  = "ev_2d8b4e3a-3f4c-4e5d-9a0b-9c8d7e6f5a4b" // derived from ev1
		tomb = "ev_3e9c5f4b-4a5d-4f6e-8b1c-0d9e8f7a6b5c" // a tombstone delivery
	)
	digest := strings.Repeat("ab", 32)
	revDigest := strings.Repeat("cd", 32)
	exec(`INSERT INTO evidence (id, source_id, source_key, source_revision, content_hash, ingested_at)
		VALUES ($1, 'src', 'K1', $2, $3, '2026-03-01T00:00:00Z')`, ev1, revDigest, digest)
	exec(`INSERT INTO evidence (id, source_id, source_key, source_revision, content_hash, revises_id, ingested_at)
		VALUES ($1, 'src', 'K1', 'chg-42', 'h-test', $2, '2026-03-02T00:00:00Z')`, ev2, ev1)
	exec(`INSERT INTO evidence (id, source_id, source_key, content_hash, derived_from)
		VALUES ($1, 'src', 'K1/page', $2, $3)`, ev3, digest, ev1)
	exec(`INSERT INTO evidence (id, source_id, source_key, content_hash, ingested_at)
		VALUES ($1, 'src', 'K1', $2, '2026-03-03T00:00:00Z')`, tomb, digest)
	exec(`INSERT INTO evidence_outbox (evidence_id) VALUES ($1)`, ev1)
	exec(`INSERT INTO observations (entity_id, predicate, value_type, value_number, occurred_at, evidence_id, base_ref)
		VALUES ('e/1', 'p', 'number', 1, '2026-03-05T10:00:00Z', $1, 'x:K1:e:p'),
		       ('e/2', 'p', 'number', 1, '2026-03-05T10:00:00Z', NULL, 'x:K2:e:p'),
		       ('e/3', 'p', 'number', 1, '2026-03-05T10:00:00Z', '', 'x:K3:e:p')`, ev1)
	exec(`INSERT INTO events (id, event_type, occurred_at, evidence_id, base_ref)
		VALUES ('evt-1', 'shipped', '2026-03-05T10:00:00Z', $1, 'x:K1')`, ev2)
	exec(`INSERT INTO entities (id, kind, first_seen_evidence) VALUES ('e/1', 'e', $1)`, ev1)
	exec(`INSERT INTO links (id, family, from_ref, to_ref, relation, state, mechanism, evidence_id,
			asserted_by, asserted_at, supporting_evidence)
		VALUES ('l-1', 'identity', 'entity:e/1', 'entity:e/2', 'same_as', 'candidate', 'rule', $1,
			'system:kernel', now(), ARRAY[$2, $3]::text[])`, ev1, ev3, ev2)
	exec(`INSERT INTO knowledge_items (id, kind, evidence_id, entity_id, asserted_at) VALUES ('ki-1', 'note', $1, 'e/1', now())`, ev2)
	exec(`INSERT INTO typed_row_retirement_log (base_ref, kind, reason, retired_by)
		VALUES ('x:K1:e:p', 'retire', $1, $2), ('x:K2:e:p', 'retire', 'superseded', 'mapping_revision:4')`,
		domain.RetireSourceDeleted, tomb)
	exec(`INSERT INTO conformance_evaluations (id, namespace_id, entity_id, property, observation_ref, evidence_id,
			value, observed_at, verdict, evaluated_at)
		VALUES ('ce-1', 'default', 'e/1', 'p', 'o-1', $1, 1, '2026-03-05T10:00:00Z', 'pass', now())`, ev1)
	// A plugin lane's table and view: core names neither; 0082 must find both.
	exec(`CREATE TABLE plugin_lane_refs (evidence_id TEXT NOT NULL REFERENCES evidence(id) ON DELETE CASCADE, note TEXT)`)
	exec(`INSERT INTO plugin_lane_refs VALUES ($1, 'carried')`, ev2)
	exec(`CREATE VIEW plugin_lane_refs_view AS SELECT evidence_id, note FROM plugin_lane_refs`)

	applyThrough(ctx, t, pool, 82)

	for _, c := range [][2]string{
		{"evidence", "id"}, {"evidence", "revises_id"}, {"evidence", "derived_from"},
		{"evidence_outbox", "evidence_id"}, {"observations", "evidence_id"}, {"events", "evidence_id"},
		{"entities", "first_seen_evidence"}, {"links", "evidence_id"}, {"knowledge_items", "evidence_id"},
		{"plugin_lane_refs", "evidence_id"},
	} {
		if got := columnType(ctx, t, pool, c[0], c[1]); got != "uuid" {
			t.Errorf("%s.%s is %s after 0082, want uuid", c[0], c[1], got)
		}
	}
	if got := columnType(ctx, t, pool, "links", "supporting_evidence"); got != "ARRAY" {
		t.Errorf("links.supporting_evidence is %s", got)
	}
	for _, c := range [][2]string{{"typed_row_retirement_log", "retired_by"}, {"conformance_evaluations", "evidence_id"}} {
		if got := columnType(ctx, t, pool, c[0], c[1]); got != "text" {
			t.Errorf("%s.%s is %s after 0082, want text (it holds other values too)", c[0], c[1], got)
		}
	}

	render := func(q string, args ...any) string {
		t.Helper()
		var s string
		if err := pool.QueryRow(ctx, q, args...).Scan(&s); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return s
	}
	if got := render(`SELECT `+objects.EvidenceIDSQL("revises_id")+` FROM evidence WHERE id = evidence_id_key($1)`, ev2); got != ev1 {
		t.Errorf("revises_id renders %q, want %q", got, ev1)
	}
	if got := render(`SELECT `+objects.EvidenceIDSQL("derived_from")+` FROM evidence WHERE id = evidence_id_key($1)`, ev3); got != ev1 {
		t.Errorf("derived_from renders %q", got)
	}
	if got := render(`SELECT ` + objects.EvidenceIDSQL("evidence_id") + ` FROM evidence_outbox`); got != ev1 {
		t.Errorf("outbox evidence renders %q", got)
	}
	if got := render(`SELECT COALESCE('ev_' || o.evidence_id::text, '') FROM observations o WHERE entity_id = 'e/1'`); got != ev1 {
		t.Errorf("observation evidence renders %q", got)
	}
	for _, e := range []string{"e/2", "e/3"} { // NULL and '' both read back as ""
		if got := render(`SELECT COALESCE('ev_' || o.evidence_id::text, '') FROM observations o WHERE entity_id = $1`, e); got != "" {
			t.Errorf("%s: an observation without evidence renders %q", e, got)
		}
	}
	if got := render(`SELECT ` + objects.EvidenceIDSQL("evidence_id") + ` FROM events WHERE id = 'evt-1'`); got != ev2 {
		t.Errorf("event evidence renders %q", got)
	}
	if got := render(`SELECT ` + objects.EvidenceIDSQL("first_seen_evidence") + ` FROM entities WHERE id = 'e/1'`); got != ev1 {
		t.Errorf("first_seen_evidence renders %q", got)
	}
	if got := render(`SELECT ` + objects.EvidenceIDSQL("evidence_id") + ` FROM knowledge_items WHERE id = 'ki-1'`); got != ev2 {
		t.Errorf("knowledge item evidence renders %q", got)
	}
	var cited string
	var supporting []string
	if err := pool.QueryRow(ctx, `SELECT `+objects.EvidenceIDSQL("evidence_id")+`, supporting_evidence::text[] FROM links WHERE id = 'l-1'`).
		Scan(&cited, &supporting); err != nil {
		t.Fatal(err)
	}
	if cited != ev1 || len(supporting) != 2 || string(domain.EvidenceIDFromKey(supporting[0])) != ev3 ||
		string(domain.EvidenceIDFromKey(supporting[1])) != ev2 {
		t.Errorf("link = %q %v, want %q [%q %q] in order", cited, supporting, ev1, ev3, ev2)
	}
	// The link fence's unnest joins the uuid elements to evidence.id.
	if n := count(ctx, t, pool, `SELECT count(*) FROM links l, unnest(l.supporting_evidence) s(id) JOIN evidence e ON e.id = s.id`); n != 2 {
		t.Errorf("supporting evidence joins %d evidence rows, want 2", n)
	}

	// Digests: bytes for a digest, the text for anything else; renders back exactly.
	type digestRow struct {
		id, hash, rev string
		hashKey       int
	}
	for _, want := range []digestRow{
		{ev1, digest, revDigest, 32},
		{ev2, "h-test", "chg-42", 0},
		{ev3, digest, "", 32},
	} {
		var hash, rev, hashText string
		var hashKey []byte
		if err := pool.QueryRow(ctx, `SELECT `+objects.EvidenceDigestSQL("e", "content_hash")+`, `+
			objects.EvidenceDigestSQL("e", "source_revision")+`, content_hash_key, content_hash
			FROM evidence e WHERE id = evidence_id_key($1)`, want.id).Scan(&hash, &rev, &hashKey, &hashText); err != nil {
			t.Fatal(err)
		}
		if hash != want.hash || rev != want.rev {
			t.Errorf("%s: digests render (%q, %q), want (%q, %q)", want.id, hash, rev, want.hash, want.rev)
		}
		if len(hashKey) != want.hashKey {
			t.Errorf("%s: content_hash_key has %d bytes, want %d", want.id, len(hashKey), want.hashKey)
		}
		if want.hashKey > 0 && hashText != "" {
			t.Errorf("%s: the digest's hex stays in content_hash (%q) beside its key", want.id, hashText)
		}
		got := hashText // the Go side of the split: key hex when non-empty, else text
		if len(hashKey) > 0 {
			got = hex.EncodeToString(hashKey)
		}
		if got != want.hash {
			t.Errorf("%s: Go rendering %q, want %q", want.id, got, want.hash)
		}
	}
	revKey, _ := hex.DecodeString(revDigest)
	// The replay key is the split form under its old name: a second row of
	// (src, K1, revDigest) is refused.
	if _, err := pool.Exec(ctx, `INSERT INTO evidence (id, source_id, source_key, source_revision_key, source_revision, content_hash)
		VALUES (evidence_id_key('ev_4fad6a5c-5b6e-4a7f-9c2d-1e0f9a8b7c6d'), 'src', 'K1', $1, '', 'h')
		ON CONFLICT ON CONSTRAINT evidence_source_revision_unique DO NOTHING`, revKey); err != nil {
		t.Fatalf("insert through evidence_source_revision_unique: %v", err)
	}
	if n := count(ctx, t, pool, `SELECT count(*) FROM evidence WHERE source_key = 'K1' AND source_revision_key = $1`, revKey); n != 1 {
		t.Errorf("%d rows hold (src, K1, revDigest): the replay key no longer refuses the second", n)
	}

	// Foreign keys are back, with their actions; the plugin table's too.
	for _, want := range []string{"evidence_outbox", "events", "entities", "links", "knowledge_items", "plugin_lane_refs", "evidence"} {
		if n := count(ctx, t, pool, `SELECT count(*) FROM pg_constraint
			WHERE contype = 'f' AND confrelid = 'evidence'::regclass AND conrelid = $1::regclass`, want); n == 0 {
			t.Errorf("%s lost its foreign key to evidence(id)", want)
		}
	}
	if n := count(ctx, t, pool, `SELECT count(*) FROM pg_constraint WHERE conrelid = 'plugin_lane_refs'::regclass
		AND contype = 'f' AND confdeltype = 'c'`); n != 1 {
		t.Error("the plugin foreign key lost ON DELETE CASCADE")
	}
	if _, err := pool.Exec(ctx, `INSERT INTO plugin_lane_refs VALUES ('00000000-0000-4000-8000-00000000dead', 'x')`); err == nil {
		t.Error("the plugin foreign key does not refuse a missing evidence row")
	}
	if got := render(`SELECT 'ev_' || evidence_id::text FROM plugin_lane_refs_view WHERE note = 'carried'`); got != ev2 {
		t.Errorf("the recreated view reads %q", got)
	}

	// Text holders compare through evidence_id_key / the rendering.
	if got := render(`SELECT tomb.source_key FROM typed_row_retirement_log rl
		JOIN evidence tomb ON tomb.id = evidence_id_key(rl.retired_by) WHERE rl.base_ref = 'x:K1:e:p'`); got != "K1" {
		t.Errorf("the tombstone named by retired_by joins %q", got)
	}
	if n := count(ctx, t, pool, `SELECT count(*) FROM typed_row_retirement_log rl
		JOIN evidence tomb ON tomb.id = evidence_id_key(rl.retired_by)`); n != 1 {
		t.Errorf("%d retirement entries join a tombstone, want 1 ('mapping_revision:4' names none)", n)
	}
	if n := count(ctx, t, pool, `SELECT count(*) FROM conformance_evaluations ce
		JOIN observations o ON `+objects.EvidenceIDSQL("o.evidence_id")+` = ce.evidence_id`); n != 1 {
		t.Errorf("conformance evaluations join %d observations by evidence id, want 1", n)
	}
	if n := count(ctx, t, pool, `SELECT count(*) FROM pg_proc WHERE proname = 'evidence_id_form_violations'`); n != 0 {
		t.Error("0082 left the report function behind")
	}
	if n := count(ctx, t, pool, `SELECT count(*) FROM evidence WHERE id = ANY(evidence_id_keys(ARRAY[$1, 'ev-1', '']::text[]))`, ev1); n != 1 {
		t.Errorf("evidence_id_keys over a mixed list matches %d rows, want 1 (ids without a storage form match nothing)", n)
	}
}

// 0081 refuses — nothing written — while an evidence id that is not
// ev_<uuid> is stored, in evidence.id or in a holder without a foreign key, and
// names the holders and examples. Such ids are never rewritten.
func TestEvidenceIDStorage0081_RefusesIDsWithoutAStorageForm_Pg(t *testing.T) {
	ctx, pool, _ := guardPool(t)
	applyThrough(ctx, t, pool, 80)
	for _, q := range []string{
		`INSERT INTO evidence (id, source_id, source_key, content_hash) VALUES ('ev-1', 'src', 'K1', 'h')`,
		`INSERT INTO evidence (id, source_id, source_key, content_hash) VALUES ('ev_5a0b7c6d-6c7f-4b8a-8d3e-2f1a0b9c8d7e', 'src', 'K2', 'h')`,
		`INSERT INTO observations (entity_id, predicate, value_type, value_number, occurred_at, evidence_id, base_ref)
			VALUES ('e/1', 'p', 'number', 1, '2026-03-05T10:00:00Z', 'EV_UPPER', 'x:K1:e:p')`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	m := embeddedMigration(t, 81)
	err := applyMigration(ctx, pool, m)
	if err == nil {
		t.Fatal("0081 applied over evidence ids without a storage form")
	}
	for _, want := range []string{"0081", "evidence.id", "ev-1", "observations.evidence_id", "EV_UPPER"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal %q does not name %q", err, want)
		}
	}
	if n := count(ctx, t, pool, `SELECT count(*) FROM schema_migrations WHERE version = 81`); n != 0 {
		t.Error("0081 was recorded as applied after refusing")
	}
	if got := columnType(ctx, t, pool, "evidence", "content_hash_key"); got != "" {
		t.Error("the refused 0081 left schema changes behind")
	}
	if n := count(ctx, t, pool, `SELECT count(*) FROM evidence WHERE id = 'ev-1'`); n != 1 {
		t.Error("the refused id was rewritten or removed")
	}
}

// 0082 re-checks: an id written after 0081 (by a binary of the previous
// release) without a storage form refuses 0082 the same way.
func TestEvidenceIDStorage0082_RechecksBeforeConverting_Pg(t *testing.T) {
	ctx, pool, _ := guardPool(t)
	applyThrough(ctx, t, pool, 81)
	if _, err := pool.Exec(ctx, `INSERT INTO evidence (id, source_id, source_key, content_hash) VALUES ('shadow:K1', 'src', 'K1', 'h')`); err != nil {
		t.Fatal(err)
	}
	err := applyMigration(ctx, pool, embeddedMigration(t, 82))
	if err == nil || !strings.Contains(err.Error(), "0082") || !strings.Contains(err.Error(), "shadow:K1") {
		t.Fatalf("0082 over an id without a storage form = %v, want the refusal naming it", err)
	}
	if got := columnType(ctx, t, pool, "evidence", "id"); got != "text" {
		t.Errorf("the refused 0082 changed evidence.id to %s", got)
	}
}

func embeddedMigration(t *testing.T, version int64) migration {
	t.Helper()
	migs, err := loadMigrations(splitTestDim)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range migs {
		if m.version == version {
			return m
		}
	}
	t.Fatalf("migration %d is not embedded", version)
	return migration{}
}

// columnType is information_schema's data_type of table.column ("" when absent).
func columnType(ctx context.Context, t *testing.T, pool *pgxpool.Pool, table, column string) string {
	t.Helper()
	var dt string
	err := pool.QueryRow(ctx, `SELECT COALESCE(max(data_type), '') FROM information_schema.columns
		WHERE table_schema = current_schema() AND table_name = $1 AND column_name = $2`, table, column).Scan(&dt)
	if err != nil {
		t.Fatal(err)
	}
	return dt
}
