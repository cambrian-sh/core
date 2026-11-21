package migrate

import (
	"regexp"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/objects"
)

// ADR-0147 D17 step 3 (ENG-2476): 0081 checks and fills and is not
// destructive; 0082 rewrites the evidence-id columns and clears the digest
// hex, so it carries the destructive marker (the runner snapshots a database
// with history before it, AGENTS.md §2.8).
func TestLoadMigrations_EvidenceIDStorage(t *testing.T) {
	migs, err := loadMigrations(4)
	if err != nil {
		t.Fatalf("loadMigrations: %v", err)
	}
	byVersion := map[int64]migration{}
	for _, m := range migs {
		byVersion[m.version] = m
	}
	check, ok := byVersion[81]
	if !ok || check.name != "evidence_id_storage_check" {
		t.Fatalf("migration 81 = %+v, want evidence_id_storage_check", check)
	}
	if check.destructive {
		t.Error("0081 only adds and fills: it must not be destructive")
	}
	if !strings.Contains(check.sql, NotDestructiveMarker+" adds helper functions") {
		t.Error("0081 must carry the not-destructive marker naming what it adds")
	}
	for _, want := range []string{
		"CREATE OR REPLACE FUNCTION evidence_id_key(",
		"CREATE OR REPLACE FUNCTION evidence_id_keys(",
		"CREATE OR REPLACE FUNCTION evidence_id_form_violations(",
		"RAISE EXCEPTION", // the precondition refuses
		"ADD COLUMN IF NOT EXISTS content_hash_key BYTEA",
		"ADD COLUMN IF NOT EXISTS source_revision_key BYTEA",
	} {
		if !strings.Contains(check.sql, want) {
			t.Errorf("0081 lacks %q", want)
		}
	}
	for _, line := range strings.Split(check.sql, "\n") {
		l := strings.ToUpper(strings.TrimSpace(line))
		if strings.HasPrefix(l, "--") {
			continue
		}
		if strings.Contains(l, "DROP ") || strings.Contains(l, "DELETE ") || strings.Contains(l, "TRUNCATE") || strings.Contains(l, " TYPE ") {
			t.Errorf("0081 must drop, delete and retype nothing: %q", line)
		}
	}

	sw, ok := byVersion[82]
	if !ok || sw.name != "evidence_id_storage_switch" {
		t.Fatalf("migration 82 = %+v, want evidence_id_storage_switch", sw)
	}
	if !sw.destructive || !IsDestructive(sw.sql) {
		t.Error("0082 rewrites evidence ids and clears digest hex: it must carry the destructive marker")
	}
	for _, want := range []string{
		"FROM evidence_id_form_violations()", // re-checks before converting
		"c.confrelid = 'evidence'::regclass", // every FK to evidence, from the catalog
		"pg_get_constraintdef", "pg_get_viewdef",
		"ALTER COLUMN id TYPE uuid USING substr(id, 4)::uuid",
		"ALTER COLUMN evidence_id TYPE uuid",
		"TYPE uuid[] USING evidence_id_keys(supporting_evidence)",
		"ADD CONSTRAINT evidence_source_revision_unique",
		"UNIQUE (namespace_id, source_id, source_key, source_revision_key, source_revision)",
		"DROP FUNCTION IF EXISTS evidence_id_form_violations()",
	} {
		if !strings.Contains(sw.sql, want) {
			t.Errorf("0082 lacks %q", want)
		}
	}
	// The functions the stores call at every read filter stay.
	for _, fn := range []string{"evidence_id_key(text)", "evidence_id_keys(text[])"} {
		if strings.Contains(sw.sql, "DROP FUNCTION IF EXISTS "+fn) {
			t.Errorf("0082 drops %s, which the stores' read filters call", fn)
		}
	}
	// No core migration statement names a plugin object (comments may explain).
	for _, line := range strings.Split(check.sql+"\n"+sw.sql, "\n") {
		if l := strings.TrimSpace(line); !strings.HasPrefix(l, "--") && strings.Contains(l, "ingress_studio") {
			t.Errorf("0081/0082 must find plugin tables through the catalog, never by name: %q", line)
		}
	}
}

// evidence_id_key's pattern in 0081 and domain.EvidenceStorageKey agree on
// every candidate: the SQL that strips the prefix at a read filter and the Go
// that strips it at a write accept exactly the same ids (a differential check,
// so the two forms cannot drift).
func TestEvidenceIDKey_SQLPatternMatchesTheGoRule(t *testing.T) {
	check := embeddedMigrationUnit(t, 81)
	m := regexp.MustCompile(`v ~ '([^']+)'`).FindStringSubmatch(check)
	if m == nil {
		t.Fatal("0081's evidence_id_key pattern not found")
	}
	sqlRule := regexp.MustCompile(m[1])
	cands := []string{
		"", "ev-1", "ev_", "ev_r1m_1", "shadow:K1", "EV_UPPER", "pgled-cite-ev",
		"ev_0b6f2c1e-1d2a-4c3b-9e8f-7a6b5c4d3e2f",
		"ev_0B6F2C1E-1D2A-4C3B-9E8F-7A6B5C4D3E2F",
		"ev_{0b6f2c1e-1d2a-4c3b-9e8f-7a6b5c4d3e2f}",
		"ev_0b6f2c1e1d2a4c3b9e8f7a6b5c4d3e2f",
		"ev_0b6f2c1e-1d2a-4c3b-9e8f-7a6b5c4d3e2f\n",
		"xev_0b6f2c1e-1d2a-4c3b-9e8f-7a6b5c4d3e2f",
		"ev_00000000-0000-0000-0000-000000000000",
	}
	for i := 0; i < 20; i++ {
		cands = append(cands, string(domain.NewEvidenceID()), "ev_"+strings.ToUpper(uuid.NewString()))
	}
	for _, c := range cands {
		_, err := domain.EvidenceStorageKey(domain.EvidenceID(c))
		if goOK, sqlOK := err == nil, sqlRule.MatchString(c); goOK != sqlOK {
			t.Errorf("%q: Go accepts=%v, SQL pattern accepts=%v", c, goOK, sqlOK)
		}
	}
}

// The SQL renderings the stores use read the forms 0082 leaves.
func TestEvidenceSQLRenderings(t *testing.T) {
	if got, want := objects.EvidenceIDSQL("o.evidence_id"), "('ev_' || o.evidence_id::text)"; got != want {
		t.Errorf("EvidenceIDSQL = %s, want %s", got, want)
	}
	if got, want := objects.EvidenceIDOrEmptySQL("x.evidence_id"), "COALESCE('ev_' || x.evidence_id::text, '')"; got != want {
		t.Errorf("EvidenceIDOrEmptySQL = %s, want %s", got, want)
	}
	if got, want := objects.EvidenceDigestSQL("e", "content_hash"),
		"(CASE WHEN octet_length(e.content_hash_key) > 0 THEN encode(e.content_hash_key, 'hex') ELSE e.content_hash END)"; got != want {
		t.Errorf("EvidenceDigestSQL = %s, want %s", got, want)
	}
	if got := objects.EvidenceDigestSQL("", "source_revision"); !strings.Contains(got, "octet_length(source_revision_key)") ||
		strings.Contains(got, ".source_revision") {
		t.Errorf("EvidenceDigestSQL without an alias = %s", got)
	}
	sw := embeddedMigrationUnit(t, 82)
	for _, col := range []string{"content_hash_key", "source_revision_key"} {
		if !strings.Contains(sw, "ALTER COLUMN "+col+" SET DEFAULT ''::bytea") || !strings.Contains(sw, "ALTER COLUMN "+col+" SET NOT NULL") {
			t.Errorf("0082 must make %s NOT NULL DEFAULT '' (empty = no digest, what EvidenceDigestSQL reads)", col)
		}
	}
}

func embeddedMigrationUnit(t *testing.T, version int64) string {
	t.Helper()
	migs, err := loadMigrations(4)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range migs {
		if m.version == version {
			return m.sql
		}
	}
	t.Fatalf("migration %d is not embedded", version)
	return ""
}
