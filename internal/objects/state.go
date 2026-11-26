package objects

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cambrian-sh/core/domain"
)

// The maintainer (ADR-0149 D3 "Not a second source of truth", D8). This file
// holds the ONLY statements that write object table rows; an architecture test
// (arch_test.go) fails the build if any other file does.

// NotRetired is the predicate every counted read of a typed row carries
// (ADR-0147 D6): the row's identity has no live retirement. alias is the
// table alias, or the table name when the query has none. A row with an empty
// identity can never be retired (a retirement's base_ref is never empty), so
// it always passes. The one rendering: the postgres stores use it too.
func NotRetired(alias string) string {
	return ` AND NOT EXISTS (SELECT 1 FROM typed_row_retirements rt
		WHERE ` + RetirementMatches("rt", alias) + `
		  AND rt.reinstated_at IS NULL)`
}

// NotRetiredAt is the observed-view retirement predicate as of a time
// (ADR-0161 D5): no retirement interval of the row's identity covers T. The
// intervals are [retire, reinstate) in typed_row_retirement_log, so the row
// counts at T unless the latest log entry at or before T is a 'retire' (a
// retire and a reinstate stamped at one instant are ordered by entry id).
// tParam is the placeholder of T. NotRetired is this predicate at "now",
// answered from the derived current state; the as-of reads (D6, M1-T9)
// render this one.
func NotRetiredAt(alias, tParam string) string {
	return ` AND NOT EXISTS (SELECT 1 FROM (SELECT rl.kind FROM typed_row_retirement_log rl
		WHERE ` + RetirementMatches("rl", alias) + `
		  AND rl.at <= ` + tParam + `
		ORDER BY rl.at DESC, rl.id DESC LIMIT 1) last_rl WHERE last_rl.kind = 'retire')`
}

// Typed-row identity in SQL (ADR-0147 D17, ENG-2475). A typed row stores its
// identity as base_ref, mapping_revision, source_revision_key (a digest source
// revision as 32 bytes) and source_revision (the text form; since D17 only a
// non-digest revision is written there, while a row written before keeps the
// digest's hex beside its key). These render the identity's parts as non-NULL
// values — the form the unique identity indexes (migration 0080) and the
// retirement tables (typed_row_retirements, typed_row_retirement_log: base_ref,
// mapping_revision, source_revision_key, source_revision_text, all NOT NULL)
// hold — so equality on them is an index probe, never IS NOT DISTINCT FROM.
// alias "" renders bare column names (an ON CONFLICT target, an index).

func identityCol(alias, col string) string {
	if alias == "" {
		return col
	}
	return alias + "." + col
}

// IdentityRevision is the identity's mapping revision: 0 for none.
func IdentityRevision(alias string) string {
	return "COALESCE(" + identityCol(alias, "mapping_revision") + ", 0)"
}

// IdentityKey is the identity's digest source revision: empty bytes for none.
func IdentityKey(alias string) string {
	return "COALESCE(" + identityCol(alias, "source_revision_key") + ", ''::bytea)"
}

// IdentityRevisionText is the identity's non-digest source revision: "" when
// the revision is a digest (held by the key) or none is known.
func IdentityRevisionText(alias string) string {
	return "CASE WHEN " + identityCol(alias, "source_revision_key") + " IS NULL THEN COALESCE(" +
		identityCol(alias, "source_revision") + ", '') ELSE '' END"
}

// RetirementMatches renders "the retirement-table row aliased rt names the
// identity of the typed row aliased alias".
func RetirementMatches(rt, alias string) string {
	return rt + ".namespace_id = " + identityCol(alias, "namespace_id") +
		" AND " + rt + ".base_ref = " + identityCol(alias, "base_ref") +
		" AND " + rt + ".mapping_revision = " + IdentityRevision(alias) +
		" AND " + rt + ".source_revision_key = " + IdentityKey(alias) +
		" AND " + rt + ".source_revision_text = " + IdentityRevisionText(alias)
}

// IdentityConflictTarget is the ON CONFLICT target of a typed-row insert: the
// unique identity index of observations (withOccurredAt) or events, exactly as
// migration 0080 builds it (TestMigration0080_IndexesMatchTheConflictTargets
// pins the two).
func IdentityConflictTarget(withOccurredAt bool) string {
	cols := "namespace_id, base_ref, (" + IdentityRevision("") + "), (" + IdentityKey("") + "), (" + IdentityRevisionText("") + ")"
	if withOccurredAt {
		cols += ", occurred_at"
	}
	return "(" + cols + ") WHERE base_ref <> ''"
}

// SourceRefSQL renders the typed row's identity as its external string in SQL
// — domain.TypedRowIdentity.SourceRef's rule — for the one read that filters
// on it (an events listing by ref prefix). Every other read selects the parts
// and renders them in Go; a Pg test pins the two renderings to each other.
func SourceRefSQL(alias string) string {
	return "(CASE WHEN " + IdentityRevision(alias) + " <= 0 THEN " + identityCol(alias, "base_ref") +
		" ELSE " + identityCol(alias, "base_ref") + " || '@r' || " + identityCol(alias, "mapping_revision") +
		" || COALESCE('#' || COALESCE(encode(" + identityCol(alias, "source_revision_key") + ", 'hex'), NULLIF(" +
		identityCol(alias, "source_revision") + ", '')), '') END)"
}

// ApplyStateTx recomputes the object rows of entityIDs in namespace, inside
// tx — the transaction of the history write that may have changed them. Every
// write path that changes "current" calls it: observation writes, retirements
// and reinstatements, knowledge item writes and re-derivations, erasures and
// fact resets. An entity that is not an object of a table kind costs one
// advisory lock and nothing else.
//
// namespace must already be normalised (the stores' default namespace).
//
// Each entity is recomputed from history under a per-entity transaction lock,
// so two writers of one object serialise and the second reads the first's
// committed row (READ COMMITTED). The lock is taken BEFORE the declarations are
// consulted: a rebuild that starts after a live declarations change therefore
// either waits for an in-flight writer or is followed by one that already sees
// the new declarations.
func ApplyStateTx(ctx context.Context, tx pgx.Tx, kinds domain.KindSource, namespace string, entityIDs ...string) error {
	for _, e := range dedupe(entityIDs) {
		if err := applyEntity(ctx, tx, kinds, namespace, e, nil, false); err != nil {
			return err
		}
	}
	return nil
}

// LockedInsertCTE is the CTE a history INSERT puts in front of itself to take
// the entity's object lock IN the insert statement (ENG-1103; owner decision
// 2026-11-19): `WITH l AS (SELECT pg_advisory_xact_lock($n)) INSERT … SELECT …
// FROM l`. Reading FROM l makes the lock part of the insert's own execution, so
// it cannot be skipped or deferred; it is a transaction lock, so it is held
// until the explicit transaction commits. keyParam is the placeholder of the
// EntityLockKey argument. The caller then calls ApplyLockedStateTx in the same
// transaction instead of ApplyStateTx — one round trip less, the same lock.
func LockedInsertCTE(keyParam string) string {
	return "WITH l AS (SELECT " + lockExprs(keyParam) + ")"
}

// lockExprs is the one lock statement's select list: the declarations key
// SHARED (every object-row writer holds it, so Rebuild's barrier can wait for
// them), then the entity's key exclusively. Both are transaction locks.
func lockExprs(entityKeyParam string) string {
	return "pg_advisory_xact_lock_shared(" + fmt.Sprint(declarationsLockKey) + "), pg_advisory_xact_lock(" + entityKeyParam + "::bigint)"
}

// declarationsLockKey is the barrier between object-row writers and a rebuild
// (ENG-1103). Rebuild lists entities from COMMITTED history, so an in-flight
// writer of a NEW entity — inserted, not committed, and having read the old
// declarations after its entity lock — is in no list and nobody would write
// its row (found by TestPg_ObservationWritersRacingATableApplyLoseNothing on
// the code before this). Every writer holds this key shared while it reads
// the declarations; Rebuild takes it exclusively once, after the live
// declarations were swapped in and before it lists entities: it waits for
// every writer that may have read the old declarations, and every writer that
// locks after it reads the new ones.
var declarationsLockKey = entityLockKey("*", "objects:declarations")

// EntityLockKey is the per-entity advisory lock key every object-row writer
// serialises on (ApplyStateTx, the rebuild, LockedInsertCTE).
func EntityLockKey(ns, entity string) int64 { return entityLockKey(ns, entity) }

// ApplyLockedStateTx is ApplyStateTx for one entity whose lock the caller
// already took in this transaction through LockedInsertCTE, in the history
// INSERT itself (ENG-1103). Everything after the lock is unchanged: the
// declarations are consulted only now, after the lock, so the ontology
// rebuild — which switches the registry before it takes entity locks — still
// either waits for this writer or is followed by one that sees the new
// declarations. It never skips the lock: the lock happened, earlier, in the
// same transaction.
func ApplyLockedStateTx(ctx context.Context, tx pgx.Tx, kinds domain.KindSource, namespace, entityID string) error {
	if entityID == "" {
		return nil
	}
	return applyEntity(ctx, tx, kinds, namespace, entityID, nil, true)
}

// ApplyLockedStatesTx is ApplyLockedStateTx for many entities of one namespace
// whose locks the caller already took in tx (LockEntitiesTx, the chunk merge of
// ADR-0162 D2). It computes exactly what applyEntity computes per entity — the
// same reads, the same Current, the same class triples, the same upsert or
// delete — but pipelines the statements (ENG-2462): every entity's reads go to
// the server in one batch, the class triples of all of them are interned in one
// statement, and every row write goes in one more batch. Entity by entity, a
// 1,000-record chunk paid five or six sequential round trips per entity; this
// pays three per chunk. The declarations are consulted once, after the locks,
// as applyEntity consults them.
//
// Rejected: a set-based SQL recompute — Current (source ranking, conflicts,
// units, freshness) is Go, and a second rendering of it in SQL would be a
// second source of truth (ADR-0149 D3).
func ApplyLockedStatesTx(ctx context.Context, tx pgx.Tx, kinds domain.KindSource, namespace string, entityIDs []string) error {
	reg := kinds.KindsFor(namespace)
	type job struct {
		entity     string
		spec       domain.KindSpec
		obs, items []Candidate
		conf       map[string]time.Time
		mint       *classTriple
		st         State
		pairs      []classTriple
	}
	var jobs []*job
	for _, e := range dedupe(entityIDs) {
		if spec, ok := reg.ObjectKind(e); ok && spec.Table {
			jobs = append(jobs, &job{entity: e, spec: spec})
		}
	}
	if len(jobs) == 0 {
		return nil
	}
	// Reads: readCandidates' two statements, readConfirmations' (a kind with
	// freshness) and rowClasses' mint read, for every entity, in one batch.
	reads := &pgx.Batch{}
	for _, j := range jobs {
		reads.Queue(candidateObservationsSQL, namespace, j.entity).Query(func(rows pgx.Rows) (err error) {
			j.obs, err = scanObservationCandidates(rows)
			return err
		})
		reads.Queue(candidateItemsSQL, namespace, j.entity).Query(func(rows pgx.Rows) (err error) {
			j.items, err = scanItemCandidates(rows, reg)
			return err
		})
		if hasFreshness(j.spec) {
			reads.Queue(confirmationsSQL, namespace, j.entity).Query(func(rows pgx.Rows) (err error) {
				j.conf, err = scanConfirmations(rows)
				return err
			})
		}
		reads.Queue(mintClassSQL, j.entity, namespace).QueryRow(func(row pgx.Row) (err error) {
			j.mint, err = scanMintClass(row)
			return err
		})
	}
	if err := tx.SendBatch(ctx, reads).Close(); err != nil {
		return fmt.Errorf("objects: read history of %d entities: %w", len(jobs), err)
	}
	// Current and the class triples of every entity that still has history.
	var all []classTriple
	seen := map[string]bool{}
	for _, j := range jobs {
		cands := append(append([]Candidate(nil), j.obs...), j.items...)
		if len(cands) == 0 {
			continue
		}
		j.st = Current(j.spec, cands)
		if j.conf != nil {
			ApplyConfirmations(j.spec, &j.st, j.conf)
		}
		j.pairs = classTriplesOf(j.spec, j.st, j.mint)
		for _, c := range j.pairs {
			if k := c.key(); !seen[k] {
				seen[k] = true
				all = append(all, c)
			}
		}
	}
	ids, err := internClassMap(ctx, tx, all)
	if err != nil {
		return fmt.Errorf("objects: fence classes of %d entities: %w", len(jobs), err)
	}
	// Writes: each entity's upsert, or its delete when no history is left.
	writes := &pgx.Batch{}
	for _, j := range jobs {
		if len(j.obs)+len(j.items) == 0 {
			writes.Queue(deleteRowSQL(j.spec.Kind), namespace, j.entity)
			continue
		}
		classes := make([]int32, 0, len(j.pairs))
		for _, c := range j.pairs {
			classes = append(classes, ids[c.key()])
		}
		sort.Slice(classes, func(a, b int) bool { return classes[a] < classes[b] })
		sql, args, err := upsertRowSQL(j.spec, reg.Version(), namespace, j.entity, j.st, classes)
		if err != nil {
			return err
		}
		writes.Queue(sql, args...)
	}
	if err := tx.SendBatch(ctx, writes).Close(); err != nil {
		return fmt.Errorf("objects: write %d objects: %w", len(jobs), err)
	}
	return nil
}

// LockEntitiesTx takes, in tx, the locks ApplyLockedStateTx expects for many
// entities at once: the declarations key shared, then every entity's key
// exclusively, in sorted entity order — the order ApplyStateTx locks a set in,
// so two multi-entity writers cannot deadlock each other (ADR-0162 D2, the
// chunk merge). The caller then writes the history rows and calls
// ApplyLockedStateTx per touched entity in the same transaction.
//
// Every key is held until commit, and Postgres keeps advisory locks in its
// shared lock table (max_locks_per_transaction x max_connections slots), so
// the caller bounds how many entities one transaction locks.
func LockEntitiesTx(ctx context.Context, tx pgx.Tx, namespace string, entityIDs []string) error {
	ids := dedupe(entityIDs)
	if len(ids) == 0 {
		return nil
	}
	keys := make([]int64, len(ids))
	for i, e := range ids {
		keys[i] = entityLockKey(namespace, e)
	}
	// Two statements, declarations first: in one select list the entity locks
	// could run as an InitPlan before the shared key, and a rebuild holding
	// the declarations key exclusively while waiting on one of our entities
	// would then deadlock with us.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(`+fmt.Sprint(declarationsLockKey)+`)`); err != nil {
		return fmt.Errorf("objects: declarations lock: %w", err)
	}
	// The aggregate consumes the ordered subquery row by row, so the entity
	// locks are taken in the sorted order.
	if _, err := tx.Exec(ctx, `SELECT count(pg_advisory_xact_lock(k))
		FROM (SELECT k FROM unnest($1::bigint[]) WITH ORDINALITY AS u(k, o) ORDER BY o) s`, keys); err != nil {
		return fmt.Errorf("objects: lock %d entities: %w", len(keys), err)
	}
	return nil
}

func dedupe(ids []string) []string {
	out := make([]string, 0, len(ids))
	seen := map[string]bool{}
	for _, id := range ids {
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	sort.Strings(out) // a stable lock order across writers
	return out
}

func entityLockKey(ns, entity string) int64 {
	h := fnv.New64a()
	fmt.Fprintf(h, "objects|%s|%s", ns, entity)
	return int64(h.Sum64()) //nolint:gosec // deliberate wraparound: the lock key only needs stability
}

// applyEntity recomputes one entity's row. rebuilding names the table a rebuild
// is walking: a row there whose entity is no longer an object of that table's
// kind is removed.
//
// locked: the caller took the entity's transaction lock earlier in tx
// (LockedInsertCTE); otherwise it is taken here.
func applyEntity(ctx context.Context, tx pgx.Tx, kinds domain.KindSource, ns, entity string, rebuilding *Table, locked bool) error {
	if !locked {
		if _, err := tx.Exec(ctx, `SELECT `+lockExprs("$1"), entityLockKey(ns, entity)); err != nil {
			return fmt.Errorf("objects: lock %s: %w", entity, err)
		}
	}
	reg := kinds.KindsFor(ns)
	spec, ok := reg.ObjectKind(entity)
	isObject := ok && spec.Table
	if rebuilding != nil && (!isObject || spec.Kind != rebuilding.Kind) {
		return deleteRow(ctx, tx, rebuilding.Kind, ns, entity)
	}
	if !isObject {
		return nil
	}
	cands, err := readCandidates(ctx, tx, reg, ns, entity)
	if err != nil {
		return fmt.Errorf("objects: read history of %s: %w", entity, err)
	}
	if len(cands) == 0 {
		return deleteRow(ctx, tx, spec.Kind, ns, entity)
	}
	st := Current(spec, cands)
	if hasFreshness(spec) {
		conf, err := readConfirmations(ctx, tx, ns, entity)
		if err != nil {
			return fmt.Errorf("objects: confirmations of %s: %w", entity, err)
		}
		ApplyConfirmations(spec, &st, conf)
	}
	classes, err := rowClasses(ctx, tx, spec, ns, entity, st)
	if err != nil {
		return fmt.Errorf("objects: fence classes of %s: %w", entity, err)
	}
	return upsertRow(ctx, tx, spec, reg.Version(), ns, entity, st, classes)
}

// classTriple is one canonical (tags, parties, row_tags) triple of the class
// dictionary (object_fence_classes, migrations 0043 and 0055): the three
// companions a property value's fence reads (ADR-0158 D2).
type classTriple struct {
	Tags    []string `json:"tags"`
	Parties []string `json:"parties"`
	RowTags []string `json:"row_tags"`
}

// canonical sorts and de-duplicates every side; absent parties and row tags are
// '{}'. The fence reads a triple only through set operations (and the row-tags
// side through cardinality and concatenation), so this changes no decision and
// makes one triple one dictionary row.
func canonical(tags, parties, rowTags []string) classTriple {
	set := func(xs []string) []string {
		out := make([]string, 0, len(xs))
		seen := map[string]bool{}
		for _, x := range xs {
			if !seen[x] {
				seen[x] = true
				out = append(out, x)
			}
		}
		sort.Strings(out)
		return out
	}
	return classTriple{Tags: set(tags), Parties: set(parties), RowTags: set(rowTags)}
}

// rowClasses is the row's vis_classes (ADR-0149 D6, the existence rule of
// ADR-0128 D12 interned): the dictionary ids of the triples that can make the
// object exist for a caller —
//   - every declared property's current value's (tags, parties, row_tags),
//     exactly the companions upsertRow writes; a value with no classification
//     (Tags nil, a NULL tags column) is never a class, as it is visible to no
//     filtered caller;
//   - the (classification, parties, first_seen_classification) of the mint:
//     the minting evidence's classification and parties and the minting row's
//     own classification (ADR-0158 D4; empty for an unclassified mint), read
//     with the existence rule's own join (entities.first_seen_evidence). That row
//     is written by the entity mint, which calls the maintainer when it creates
//     one (PgEntityStore.EnsureEntity), and neither it nor the evidence row is
//     ever updated, so the class cannot go stale.
//
// The object exists for a reader exactly when one of these triples passes the
// fence: the per-property fence is sqlfence.ObjectProperty(...).WithRowTags, the
// dictionary's is sqlfence.FenceClassRowTags (the same shape), and the evidence
// fence differs from it only by the present term, which a NOT NULL
// classification always passes.
func rowClasses(ctx context.Context, tx pgx.Tx, spec domain.KindSpec, ns, entity string, st State) ([]int32, error) {
	mint, err := scanMintClass(tx.QueryRow(ctx, mintClassSQL, entity, ns))
	if err != nil {
		return nil, err
	}
	return internClasses(ctx, tx, classTriplesOf(spec, st, mint))
}

// mintClassSQL reads the mint's triple ($1 entity, $2 namespace).
const mintClassSQL = `SELECT e.classification, e.parties, en.first_seen_classification
		FROM entities en JOIN evidence e ON e.id = en.first_seen_evidence
		WHERE en.id = $1 AND en.namespace_id = $2`

// scanMintClass scans mintClassSQL's row: nil when the entity has no mint row.
func scanMintClass(row pgx.Row) (*classTriple, error) {
	var tags, parties, mintTags []string
	err := row.Scan(&tags, &parties, &mintTags)
	switch {
	case err == nil:
		return &classTriple{Tags: tags, Parties: parties, RowTags: mintTags}, nil
	case errors.Is(err, pgx.ErrNoRows):
		return nil, nil
	default:
		return nil, err
	}
}

// classTriplesOf is rowClasses' distinct canonical triples: every declared
// property's current value's companions, then the mint's (nil: none).
func classTriplesOf(spec domain.KindSpec, st State, mint *classTriple) []classTriple {
	var pairs []classTriple
	seen := map[string]bool{}
	add := func(tags, parties, rowTags []string) {
		c := canonical(tags, parties, rowTags)
		if key := c.key(); !seen[key] {
			seen[key] = true
			pairs = append(pairs, c)
		}
	}
	for p := range spec.Predicates {
		if v, ok := st.Props[p]; ok && v.Tags != nil {
			add(v.Tags, v.Parties, v.RowTags)
		}
	}
	if mint != nil {
		add(mint.Tags, mint.Parties, mint.RowTags)
	}
	return pairs
}

// key is a canonical triple's identity as a map key.
func (c classTriple) key() string {
	raw, _ := json.Marshal(c) // three string slices always marshal
	return string(raw)
}

// internClasses returns the dictionary ids of triples (canonical, distinct),
// sorted, inserting the triples the dictionary lacks. The dictionary is
// append-only and unique on the triple, so a triple has one id forever and a
// retry reuses it (a pair interned before migration 0055 is the triple with
// empty row tags, under its old id). A triple another transaction inserted after this statement's
// snapshot is skipped by ON CONFLICT and not yet visible to the same statement;
// the next attempt (a new READ COMMITTED snapshot, taken after ON CONFLICT
// waited for that transaction) sees it.
//
// Waiting on another writer's uncommitted pair is the one new lock wait on the
// write path. Two transactions that each hold a NEW pair the other needs can
// deadlock; Postgres aborts one, and its history write fails and is retried
// like any transient failure. That needs two concurrent writers both minting
// new classification combinations, which is rare once a deployment's classes
// exist; pairs inside one statement are inserted in sorted order.
func internClasses(ctx context.Context, tx pgx.Tx, pairs []classTriple) ([]int32, error) {
	if len(pairs) == 0 {
		return []int32{}, nil
	}
	doc, err := json.Marshal(pairs)
	if err != nil {
		return nil, err
	}
	for attempt := 0; attempt < 3; attempt++ {
		rows, err := tx.Query(ctx, `
			WITH want AS (SELECT x.tags, x.parties, x.row_tags FROM jsonb_to_recordset($1::jsonb) AS x(tags text[], parties text[], row_tags text[])),
			ins AS (
				INSERT INTO object_fence_classes (tags, parties, row_tags)
				SELECT w.tags, w.parties, w.row_tags FROM want w
				WHERE NOT EXISTS (SELECT 1 FROM object_fence_classes c WHERE c.tags = w.tags AND c.parties = w.parties AND c.row_tags = w.row_tags)
				ORDER BY w.tags, w.parties, w.row_tags
				ON CONFLICT (tags, parties, row_tags) DO NOTHING
				RETURNING id)
			SELECT id FROM ins
			UNION SELECT c.id FROM object_fence_classes c JOIN want w ON c.tags = w.tags AND c.parties = w.parties AND c.row_tags = w.row_tags`, string(doc))
		if err != nil {
			return nil, err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[int32])
		if err != nil {
			return nil, err
		}
		if len(ids) == len(pairs) {
			sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
			return ids, nil
		}
	}
	return nil, fmt.Errorf("objects: %d fence classes did not resolve to ids", len(pairs))
}

// internClassMap is internClasses for the triples of many rows at once (the
// batched recompute, ApplyLockedStatesTx): the same statement, returning each
// triple with its id, keyed by classTriple.key.
func internClassMap(ctx context.Context, tx pgx.Tx, pairs []classTriple) (map[string]int32, error) {
	out := make(map[string]int32, len(pairs))
	if len(pairs) == 0 {
		return out, nil
	}
	doc, err := json.Marshal(pairs)
	if err != nil {
		return nil, err
	}
	for attempt := 0; attempt < 3; attempt++ {
		rows, err := tx.Query(ctx, `
			WITH want AS (SELECT x.tags, x.parties, x.row_tags FROM jsonb_to_recordset($1::jsonb) AS x(tags text[], parties text[], row_tags text[])),
			ins AS (
				INSERT INTO object_fence_classes (tags, parties, row_tags)
				SELECT w.tags, w.parties, w.row_tags FROM want w
				WHERE NOT EXISTS (SELECT 1 FROM object_fence_classes c WHERE c.tags = w.tags AND c.parties = w.parties AND c.row_tags = w.row_tags)
				ORDER BY w.tags, w.parties, w.row_tags
				ON CONFLICT (tags, parties, row_tags) DO NOTHING
				RETURNING id, tags, parties, row_tags)
			SELECT id, tags, parties, row_tags FROM ins
			UNION SELECT c.id, c.tags, c.parties, c.row_tags FROM object_fence_classes c JOIN want w ON c.tags = w.tags AND c.parties = w.parties AND c.row_tags = w.row_tags`, string(doc))
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id int32
			var tags, parties, rowTags []string
			if err := rows.Scan(&id, &tags, &parties, &rowTags); err != nil {
				rows.Close()
				return nil, err
			}
			out[canonical(tags, parties, rowTags).key()] = id
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		missing := 0
		for _, c := range pairs {
			if _, ok := out[c.key()]; !ok {
				missing++
			}
		}
		if missing == 0 {
			return out, nil
		}
	}
	return nil, fmt.Errorf("objects: %d fence classes did not resolve to ids", len(pairs))
}

// readCandidates reads what history offers for one object: per (predicate,
// source, value type) the latest non-retired observation — all Current needs
// of the observations, since it ranks by source and keeps only declared types
// — and every value of every knowledge item that is a current resolution
// winner about the entity. An entity-scoped kind contributes only its
// cross-actor row (its per-actor rows are each speaker's word, kept for
// contradictions, ADR-0106). An observation's own row classification
// (o.classification, ADR-0158 D1) rides along as the candidate's RowTags.
func readCandidates(ctx context.Context, tx pgx.Tx, reg *domain.KindRegistry, ns, entity string) ([]Candidate, error) {
	rows, err := tx.Query(ctx, candidateObservationsSQL, ns, entity)
	if err != nil {
		return nil, err
	}
	out, err := scanObservationCandidates(rows)
	if err != nil {
		return nil, err
	}
	rows, err = tx.Query(ctx, candidateItemsSQL, ns, entity)
	if err != nil {
		return nil, err
	}
	items, err := scanItemCandidates(rows, reg)
	if err != nil {
		return nil, err
	}
	out = append(out, items...)
	addCandidates(ctx, len(out)) // a read's metrics (metrics.go); a write's ctx carries none
	return out, nil
}

// candidateObservationsSQL / candidateItemsSQL are readCandidates' two reads
// ($1 namespace, $2 entity); the batched recompute (ApplyLockedStatesTx)
// queues the same statements.
var (
	candidateObservationsSQL = `
		SELECT DISTINCT ON (o.predicate, COALESCE(e.source_id, ''), o.value_type)
			o.id, o.predicate, o.value_type, o.value_date, o.value_number, o.value_text, o.value_entity_id, o.value_decimal::text,
			o.occurred_at, COALESCE(e.source_id, ''), e.classification, e.parties, COALESCE('ev_' || o.evidence_id::text, ''), o.classification,
			o.measurement, COALESCE(o.unit, ''), COALESCE(o.source_revision, '')
		FROM observations o
		LEFT JOIN evidence e ON e.id = o.evidence_id
		WHERE o.namespace_id = $1 AND o.entity_id = $2` + NotRetired("o") + `
		ORDER BY o.predicate, COALESCE(e.source_id, ''), o.value_type, ` + LatestRowOrder("o")
	candidateItemsSQL = `
		SELECT r.kind, r.actor, ki.id, ki.asserted_by, ki.asserted_at, ki.classification, COALESCE('ev_' || ki.evidence_id::text, ''),
			sv.predicate, sv.value_type, sv.value_date, sv.value_number, sv.value_text, sv.value_entity_id, sv.value_decimal::text
		FROM resolutions r
		JOIN knowledge_items ki ON ki.id = r.item_id AND NOT ki.negation
		JOIN statement_values sv ON sv.item_id = ki.id
		WHERE r.namespace_id = $1 AND r.entity_id = $2 AND r.system_to IS NULL
		ORDER BY ki.id, sv.predicate`
)

// scanObservationCandidates reads candidateObservationsSQL's rows and closes them.
func scanObservationCandidates(rows pgx.Rows) ([]Candidate, error) {
	defer rows.Close()
	var out []Candidate
	for rows.Next() {
		var c Candidate
		var id int64
		var tags, parties, rowTags []string
		var measurement []byte
		var rev string
		if err := scanValue(rows, &c, func(v ...any) []any {
			return append([]any{&id}, append(v, &c.At, &c.Source, &tags, &parties, &c.EvidenceID, &rowTags, &measurement, &c.Unit, &rev)...)
		}); err != nil {
			return nil, err
		}
		c.SourceOrder = SourceOrderOf(rev)
		if len(measurement) > 0 {
			var m domain.MeasurementContext
			if err := json.Unmarshal(measurement, &m); err != nil {
				return nil, fmt.Errorf("objects: measurement of observation %d: %w", id, err)
			}
			c.Measurement = &m
		}
		c.ID = fmt.Sprintf("o%020d", id)
		c.Tags, c.Parties = tags, parties
		if c.Tags != nil && c.Parties == nil {
			c.Parties = []string{}
		}
		if len(rowTags) > 0 { // '{}' is no row classification: nil, so the companion stays NULL
			c.RowTags = rowTags
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// scanItemCandidates reads candidateItemsSQL's rows and closes them.
func scanItemCandidates(rows pgx.Rows, reg *domain.KindRegistry) ([]Candidate, error) {
	defer rows.Close()
	var out []Candidate
	seen := map[string]bool{}
	for rows.Next() {
		var c Candidate
		var kind, actor, itemID string
		var tags []string
		if err := scanValue(rows, &c, func(v ...any) []any {
			return append([]any{&kind, &actor, &itemID, &c.Source, &c.At, &tags, &c.EvidenceID}, v...)
		}); err != nil {
			return nil, err
		}
		if reg.EntityScoped(kind) && actor != domain.ResolutionActorAll {
			continue
		}
		if key := itemID + "\x00" + c.Predicate; seen[key] {
			continue // one item can win two resolution rows
		} else {
			seen[key] = true
		}
		c.ID = "i" + itemID
		c.Tags, c.Parties = tags, []string{}
		if c.Tags == nil {
			c.Tags = []string{}
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// scanValue scans a row whose typed-value columns (predicate, value_type,
// value_date, value_number, value_text, value_entity_id, value_decimal::text) sit
// where dest places them, into c.Predicate and c.Value.
func scanValue(rows pgx.Rows, c *Candidate, dest func(value ...any) []any) error {
	var date *time.Time
	var num *float64
	var text, ent, dec *string
	if err := rows.Scan(dest(&c.Predicate, &c.Value.Type, &date, &num, &text, &ent, &dec)...); err != nil {
		return err
	}
	c.Value.Predicate = c.Predicate
	switch {
	case dec != nil:
		c.Value.Decimal = *dec
	case date != nil:
		c.Value.Date = date.UTC()
	case num != nil:
		c.Value.Number = *num
	case text != nil:
		if c.Value.Type == domain.ValueTypeGeometry {
			c.Value.Geometry = *text // ADR-0175 D7: stored as its canonical text
		} else {
			c.Value.Text = *text
		}
	case ent != nil:
		c.Value.EntityRef = *ent
	}
	c.At = c.At.UTC()
	return nil
}

// deleteRowSQL is deleteRow's statement ($1 namespace, $2 entity).
func deleteRowSQL(kind string) string {
	return `DELETE FROM ` + ident(TableName(kind)) + ` WHERE namespace_id = $1 AND entity_id = $2`
}

func deleteRow(ctx context.Context, tx pgx.Tx, kind, ns, entity string) error {
	_, err := tx.Exec(ctx, deleteRowSQL(kind), ns, entity)
	if err != nil {
		return fmt.Errorf("objects: delete %s: %w", entity, err)
	}
	return nil
}

// provenance is a property's meta in the prov / extra jsonb: who said it, when,
// from which row and evidence, and whether another source disagrees.
type provenance struct {
	Type     string   `json:"t,omitempty"`
	Value    any      `json:"v,omitempty"`
	Source   string   `json:"src"`
	At       string   `json:"at"`
	ID       string   `json:"id"`
	Evidence string   `json:"ev,omitempty"`
	Tags     []string `json:"tags,omitempty"`
	Parties  []string `json:"parties,omitempty"`
	// RowTags is an extra entry's row classification (ADR-0158 D2; read by
	// sqlfence.ObjectExtraRowTags). omitempty: an entry whose row carries none is
	// byte-identical to one written before row format 3.
	RowTags  []string `json:"row_tags,omitempty"`
	Conflict bool     `json:"conflict"`
	// Measurement is the current value's measurement context (ADR-0161 D4).
	// omitempty: a value without one is byte-identical to before.
	Measurement *domain.MeasurementContext `json:"m,omitempty"`
	// Unit is the current value's stored unit (ADR-0161 D2). omitempty: a
	// value without one is byte-identical to before, so no row-format bump;
	// rows written earlier gain it on their next write or rebuild, and the
	// reader falls back to the declared unit meanwhile.
	Unit string `json:"u,omitempty"`
	// Confirmed is the winning source's latest confirmation of the object,
	// written only for a property that declares freshness (ADR-0161 D9), so
	// every other row stays byte-identical.
	Confirmed string `json:"cf,omitempty"`
}

func provOf(p Property) provenance {
	return provenance{Source: p.Source, At: p.At.UTC().Format(time.RFC3339Nano), ID: p.ID,
		Evidence: p.EvidenceID, Conflict: p.Conflict, Measurement: p.Measurement, Unit: p.Unit}
}

// columnValue is a typed value as its column's parameter.
func columnValue(v domain.StatementValue) any {
	switch v.Type {
	case "date":
		return v.Date.UTC()
	case "number":
		return v.Number
	case "entity":
		return v.EntityRef
	case domain.ValueTypeDecimal:
		return v.Decimal // bound as ::numeric (upsertRow), exact
	case domain.ValueTypeGeometry:
		return v.Geometry // canonical text (ADR-0175 D7)
	default:
		return v.Text
	}
}

// jsonValue is a typed value inside the extra jsonb.
func jsonValue(v domain.StatementValue) any {
	if v.Type == "date" {
		return v.Date.UTC().Format(time.RFC3339Nano)
	}
	if v.Type == domain.ValueTypeDecimal {
		return v.Decimal // exact text, never a JSON number
	}
	return columnValue(v)
}

// upsertRow writes one object's row. It names only the columns spec declares
// (a column another namespace's declaration added stays NULL for this row)
// and writes nothing when the row is unchanged.
func upsertRow(ctx context.Context, tx pgx.Tx, spec domain.KindSpec, declVersion int64, ns, entity string, st State, classes []int32) error {
	sql, args, err := upsertRowSQL(spec, declVersion, ns, entity, st, classes)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, sql, args...); err != nil {
		return fmt.Errorf("objects: write %s: %w", entity, err)
	}
	return nil
}

// upsertRowSQL renders upsertRow's statement and arguments.
func upsertRowSQL(spec domain.KindSpec, declVersion int64, ns, entity string, st State, classes []int32) (string, []any, error) {
	prov := map[string]provenance{}
	for p, v := range st.Props {
		pv := provOf(v)
		if v.Confirmed != nil {
			pv.Confirmed = v.Confirmed.UTC().Format(time.RFC3339Nano)
		}
		prov[p] = pv
	}
	// A cleared property (ADR-0161 D6) has no value: its column stays NULL
	// and its prov entry, typed "cleared", records the winning clear with the
	// clearing row's classification, fenced on read like an extra entry
	// (readCleared). Rows without a clear are byte-identical to before.
	for p, v := range st.Cleared {
		pv := provOf(v)
		pv.Type, pv.Tags, pv.Parties, pv.RowTags = domain.ValueTypeCleared, v.Tags, v.Parties, v.RowTags
		if pv.Tags != nil && pv.Parties == nil {
			pv.Parties = []string{}
		}
		prov[p] = pv
	}
	extra := map[string]provenance{}
	for p, v := range st.Extra {
		e := provOf(v)
		e.Type, e.Value, e.Tags, e.Parties, e.RowTags = v.Value.Type, jsonValue(v.Value), v.Tags, v.Parties, v.RowTags
		extra[p] = e
	}
	provJSON, err := json.Marshal(prov)
	if err != nil {
		return "", nil, err
	}
	extraJSON, err := json.Marshal(extra)
	if err != nil {
		return "", nil, err
	}
	var dv *int64
	if declVersion > 0 {
		dv = &declVersion
	}
	cols := []string{colNamespace, colEntity, colExtra, colProv, colDeclVersion, colVisClasses}
	args := []any{ns, entity, extraJSON, provJSON, dv, classes}
	decimalCol := map[int]bool{} // decimal value columns take their text as ::numeric
	preds := make([]string, 0, len(spec.Predicates))
	for p := range spec.Predicates {
		preds = append(preds, p)
	}
	sort.Strings(preds)
	for _, p := range preds {
		if spec.Predicates[p].Type == domain.ValueTypeDecimal {
			decimalCol[len(cols)] = true
		}
		cols = append(cols, ValueColumn(p, spec.Predicates[p].Type), TagsColumn(p), PartiesColumn(p), RowTagsColumn(p))
		if v, ok := st.Props[p]; ok {
			// An empty row classification is written as NULL (the fence reads NULL
			// as empty): a row whose values carry none is then byte-identical to
			// what row format 2 wrote, and the format-3 rebuild skips it.
			var rowTags []string
			if len(v.RowTags) > 0 {
				rowTags = v.RowTags
			}
			args = append(args, columnValue(v.Value), v.Tags, v.Parties, rowTags)
		} else {
			args = append(args, nil, nil, nil, nil)
		}
	}
	quoted := make([]string, len(cols))
	placeholders := make([]string, len(cols))
	var set, mine, theirs []string
	for i, c := range cols {
		quoted[i] = ident(c)
		placeholders[i] = fmt.Sprintf("$%d", i+1)
		if decimalCol[i] {
			placeholders[i] += "::numeric"
		}
		if i >= 2 {
			set = append(set, quoted[i]+" = EXCLUDED."+quoted[i])
			mine = append(mine, "t."+quoted[i])
			theirs = append(theirs, "EXCLUDED."+quoted[i])
		}
	}
	sql := `INSERT INTO ` + ident(TableName(spec.Kind)) + ` AS t (` + strings.Join(quoted, ", ") + `)
		VALUES (` + strings.Join(placeholders, ", ") + `)
		ON CONFLICT (` + colNamespace + `, ` + colEntity + `) DO UPDATE SET ` + strings.Join(set, ", ") + `, ` + colUpdatedAt + ` = now()
		WHERE ROW(` + strings.Join(mine, ", ") + `) IS DISTINCT FROM ROW(` + strings.Join(theirs, ", ") + `)`
	return sql, args, nil
}

// rebuildBatch is how many objects one rebuild transaction recomputes (each
// holds one advisory lock per object until it commits).
const rebuildBatch = 500

// ErrRebuildSuperseded: the table's rebuild job now targets other
// declarations (a later ontology change, or none at all) — the walk stopped
// and the caller plans the table again (ENG-1114: the last change wins).
var ErrRebuildSuperseded = errors.New("objects: rebuild superseded by a later declarations change")

// AllProperties in a rebuild's changed set means every property and the
// row's existence may be stale until the walk ends.
const AllProperties = "*"

// RecordRebuilds records, inside the declarations transaction tx (the one
// Generate ran in), one rebuild job per stale table, and drops the job of
// every other table: Generate found it built for these declarations, so a
// pending walk towards earlier ones has nothing left to do (ENG-1114,
// migration 0094). changed names, per table, the properties the change may
// have made stale (AllProperties for all); a table missing from it counts
// as AllProperties.
//
// A job already targeting the same hash keeps its cursor and changed set, so
// a boot resumes an interrupted walk where it stopped. A job targeting other
// declarations is reset to the start and its changed set grows by the new
// one: objects it had not reached still carry the earlier change's staleness,
// and objects it had reached are stale for the new one (the last change wins).
func RecordRebuilds(ctx context.Context, tx pgx.Tx, stale []Table, changed map[string][]string) error {
	names := make([]string, 0, len(stale))
	for _, t := range stale {
		names = append(names, t.Name)
		props, ok := changed[t.Name]
		if !ok || len(props) == 0 {
			props = []string{AllProperties}
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO object_table_rebuilds (table_name, target_hash, changed_properties)
			VALUES ($1, $2, $3)
			ON CONFLICT (table_name) DO UPDATE SET
				changed_properties = CASE WHEN object_table_rebuilds.target_hash = EXCLUDED.target_hash
					THEN object_table_rebuilds.changed_properties
					ELSE ARRAY(SELECT DISTINCT x FROM unnest(object_table_rebuilds.changed_properties || EXCLUDED.changed_properties) x ORDER BY x) END,
				cursor_ns = CASE WHEN object_table_rebuilds.target_hash = EXCLUDED.target_hash THEN object_table_rebuilds.cursor_ns ELSE '' END,
				cursor_entity = CASE WHEN object_table_rebuilds.target_hash = EXCLUDED.target_hash THEN object_table_rebuilds.cursor_entity ELSE '' END,
				done = CASE WHEN object_table_rebuilds.target_hash = EXCLUDED.target_hash THEN object_table_rebuilds.done ELSE 0 END,
				started_at = CASE WHEN object_table_rebuilds.target_hash = EXCLUDED.target_hash THEN object_table_rebuilds.started_at ELSE now() END,
				target_hash = EXCLUDED.target_hash, updated_at = now()`, t.Name, t.Hash, sortedKeys(setOf(props))); err != nil {
			return fmt.Errorf("objects: record the rebuild of %s: %w", t.Name, err)
		}
	}
	if _, err := tx.Exec(ctx, `DELETE FROM object_table_rebuilds WHERE NOT (table_name = ANY($1))`, names); err != nil {
		return fmt.Errorf("objects: drop finished rebuild jobs: %w", err)
	}
	return nil
}

func setOf(xs []string) map[string]bool {
	m := make(map[string]bool, len(xs))
	for _, x := range xs {
		m[x] = true
	}
	return m
}

// RecordRebuildError notes the walk's last failure on t's job ("" clears it),
// so the job's state shows why it is not progressing.
func RecordRebuildError(ctx context.Context, pool *pgxpool.Pool, t Table, failure string) error {
	_, err := pool.Exec(ctx, `UPDATE object_table_rebuilds SET last_error = $3, updated_at = now()
		WHERE table_name = $1 AND target_hash = $2`, t.Name, t.Hash, failure)
	return err
}

// rebuildKey is one object a walk visits.
type rebuildKey struct{ ns, entity string }

// after reports whether k comes after the cursor (ns, entity) in byte order,
// the walk's order.
func (k rebuildKey) after(ns, entity string) bool {
	return k.ns > ns || (k.ns == ns && k.entity > entity)
}

// Rebuild recomputes every row of t from history through the same function the
// incremental path uses (applyEntity), so a rebuild equals the incremental
// result; it is idempotent. It walks every entity history knows under t's
// prefixes plus every row already in t (a row whose entity is no longer an
// object of t's kind is removed), in batches, and finally records t.Hash as
// the declarations t was built from. Returns the number of entities walked.
//
// The walk is t's rebuild job (object_table_rebuilds, migration 0094,
// ENG-1114): each batch commits with the job's cursor and progress, so a walk
// that stops — a crash, a restart — resumes after the last committed object;
// a table with no job gets one (every property counted as changed). When the
// job targets another hash — a later change of t's declarations reset it —
// the walk stops with ErrRebuildSuperseded and commits nothing more. The end
// records t.Hash in object_table_builds and deletes the job in one
// transaction.
//
// Writes that land while it runs maintain themselves (the live declarations
// were swapped in before it started) and serialise with it per object.
func Rebuild(ctx context.Context, pool *pgxpool.Pool, kinds domain.KindSource, t Table) (int, error) {
	if _, err := pool.Exec(ctx, `INSERT INTO object_table_rebuilds (table_name, target_hash, changed_properties)
		VALUES ($1, $2, $3) ON CONFLICT (table_name) DO NOTHING`, t.Name, t.Hash, []string{AllProperties}); err != nil {
		return 0, fmt.Errorf("objects: rebuild %s: job: %w", t.Name, err)
	}
	var target, curNS, curEntity string
	var done int64
	if err := pool.QueryRow(ctx, `SELECT target_hash, cursor_ns, cursor_entity, done FROM object_table_rebuilds WHERE table_name = $1`,
		t.Name).Scan(&target, &curNS, &curEntity, &done); err != nil {
		return 0, fmt.Errorf("objects: rebuild %s: job: %w", t.Name, err)
	}
	if target != t.Hash {
		return 0, ErrRebuildSuperseded
	}
	// The declarations barrier (declarationsLockKey): wait for every in-flight
	// writer that may have read the declarations before the swap, so its
	// history row is committed — and listed below — before the walk starts.
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, declarationsLockKey)
		return err
	}); err != nil {
		return 0, fmt.Errorf("objects: rebuild %s: declarations barrier: %w", t.Name, err)
	}
	rows, err := pool.Query(ctx, `
		SELECT namespace_id, entity_id FROM observations WHERE split_part(entity_id, '/', 1) = ANY($1)
		UNION SELECT namespace_id, entity_id FROM resolutions WHERE system_to IS NULL AND split_part(entity_id, '/', 1) = ANY($1)
		UNION SELECT namespace_id, entity_id FROM `+ident(t.Name), t.Prefixes)
	if err != nil {
		return 0, fmt.Errorf("objects: rebuild %s: list: %w", t.Name, err)
	}
	var keys []rebuildKey
	for rows.Next() {
		var k rebuildKey
		if err := rows.Scan(&k.ns, &k.entity); err != nil {
			rows.Close()
			return 0, err
		}
		keys = append(keys, k)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	// Byte order, not the database collation: the cursor is compared in Go
	// (rebuildKey.after, RebuildState.Walked), so both sides use one order.
	sort.Slice(keys, func(i, j int) bool { return keys[j].after(keys[i].ns, keys[i].entity) })
	todo := keys
	if curNS != "" || curEntity != "" {
		i := sort.Search(len(keys), func(i int) bool { return keys[i].after(curNS, curEntity) })
		todo = keys[i:]
	}
	total := done + int64(len(todo))
	for start := 0; start < len(todo); start += rebuildBatch {
		batch := todo[start:min(start+rebuildBatch, len(todo))]
		last := batch[len(batch)-1]
		err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			for _, k := range batch {
				if err := applyEntity(ctx, tx, kinds, k.ns, k.entity, &t, false); err != nil {
					return err
				}
			}
			// The cursor commits with the batch, and only while the job
			// still targets t's hash: a later change resets it, and this
			// batch's rows are then rolled back (the walk replans).
			tag, err := tx.Exec(ctx, `UPDATE object_table_rebuilds
				SET cursor_ns = $3, cursor_entity = $4, done = done + $5, total = $6, updated_at = now(), last_error = ''
				WHERE table_name = $1 AND target_hash = $2`, t.Name, t.Hash, last.ns, last.entity, len(batch), total)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return ErrRebuildSuperseded
			}
			return nil
		})
		if errors.Is(err, ErrRebuildSuperseded) {
			return int(done) + start, err
		}
		if err != nil {
			return int(done) + start, fmt.Errorf("objects: rebuild %s: %w", t.Name, err)
		}
	}
	err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `DELETE FROM object_table_rebuilds WHERE table_name = $1 AND target_hash = $2`, t.Name, t.Hash)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrRebuildSuperseded
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO object_table_builds (table_name, spec_hash, built_at) VALUES ($1, $2, now())
			ON CONFLICT (table_name) DO UPDATE SET spec_hash = EXCLUDED.spec_hash, built_at = EXCLUDED.built_at`,
			t.Name, t.Hash)
		return err
	})
	if errors.Is(err, ErrRebuildSuperseded) {
		return int(total), err
	}
	if err != nil {
		return int(total), fmt.Errorf("objects: rebuild %s: record: %w", t.Name, err)
	}
	return int(total), nil
}
