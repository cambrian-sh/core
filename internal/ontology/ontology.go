// Package ontology holds the live ontology declarations (ADR-0149 D2, D5): the
// kind and relation declarations each namespace is validated against, as
// versioned rows in ontology_declarations and as one immutable snapshot per
// namespace behind an atomic swap.
//
// Its surface is small on purpose:
//
//   - Load seeds and reads the declarations at boot;
//   - Current / KindsFor / RelationsFor return a namespace's snapshot (the
//     stores take an *Ontology as their domain.KindSource / RelationSource);
//   - Apply classifies a proposed change and applies it unless it is breaking;
//   - Violations lists existing rows the current declarations would refuse.
//
// The registries themselves are unchanged and still the only validators
// (domain.KindRegistry, domain.RelationRegistry): this package only decides
// which immutable pair is current. Apply is the one mutator, and its only
// effect on memory is a single atomic pointer swap — a write that already took
// a snapshot keeps validating against it.
package ontology

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/contentscan"
	"github.com/cambrian-sh/core/internal/objects"
)

// DefaultNamespace is where a change or a lookup that names no namespace goes
// (the substrate stores' default).
const DefaultNamespace = "default"

// BootAuthor is the author of a base row.
const BootAuthor = "boot"

// lockKey serialises declaration writers across processes (pg_advisory_xact_lock).
const lockKey int64 = 0x0149_0d2

// Ontology is the live declarations holder. Build it with Load.
type Ontology struct {
	pool        *pgxpool.Pool
	authorities []domain.ResolutionAuthority
	seed        domain.OntologyDoc

	mu  sync.Mutex // serialises Apply in this process
	cur atomic.Pointer[state]

	// past caches the snapshots DeclarationsAt built for earlier
	// declarations, keyed by pastKey. Every entry is immutable and its key
	// names exactly one set of rows (the table is append-only), so an entry
	// never goes stale.
	past sync.Map

	// jobs walks stale object tables in the background (WithBackgroundRebuilds,
	// ENG-1114); nil walks them before Load and Apply return.
	jobs *Rebuilder

	// annotations bound an applied change's annotations (ADR-0187 D1).
	annotations domain.AnnotationLimits
}

// state is one immutable generation: the base snapshot, every namespace that
// has its own declarations, and every persisted row in version order (the
// history DeclarationsAt replays). Replaced whole, never edited.
type state struct {
	base *domain.OntologySnapshot
	ns   map[string]*domain.OntologySnapshot
	rows []row
}

var (
	_ domain.KindSource         = (*Ontology)(nil)
	_ domain.RelationSource     = (*Ontology)(nil)
	_ domain.DeclarationHistory = (*Ontology)(nil)
	_ domain.OntologyPackages   = (*Ontology)(nil)
)

// Load builds the live ontology at boot.
//
// seed is what code and deployment config declare today (plugin kinds,
// CAMBRIAN_SUBSTRATE_KINDS, built-ins, the config's relations). It is validated
// FIRST, by the same registry constructors and with the same refusals as before
// this package existed, so a malformed seed still refuses the boot with the
// same message. When it differs from the last base row it is appended as a new
// base row (the first boot writes version 1); then every namespace's changes are
// replayed over it. A replayed change that no longer validates over a changed
// seed refuses the boot, naming the namespace — never a silent fallback.
//
// The object tables whose declarations changed are recorded as rebuild jobs
// in the same transaction as their DDL; a job a stopped kernel left resumes
// where it stopped (rebuilds.go). With WithBackgroundRebuilds the Rebuilder
// walks them once started; without, Load walks them before it returns.
func Load(ctx context.Context, pool *pgxpool.Pool, seed domain.OntologyDoc, authorities []domain.ResolutionAuthority, opts ...LoadOption) (*Ontology, error) {
	if _, err := domain.NewOntologySnapshot(domain.OntologyBaseNamespace, 0, seed, authorities); err != nil {
		return nil, err
	}
	o := &Ontology{pool: pool, authorities: authorities, seed: seed}
	for _, opt := range opts {
		opt(o)
	}
	all, baseVersion, err := o.seedAndRead(ctx)
	if err != nil {
		return nil, fmt.Errorf("ontology declarations: %w", err)
	}
	var nsRows []row
	for _, r := range all {
		if r.namespace != domain.OntologyBaseNamespace {
			nsRows = append(nsRows, r)
		}
	}
	st, err := build(seed, baseVersion, nsRows, authorities)
	if err != nil {
		return nil, err
	}
	st.rows = all
	// The object tables (ADR-0149 D3) follow the declarations: generated before
	// the snapshot is installed, so no write can reach a table that does not
	// exist yet, then rebuilt from history where their declarations changed.
	// A boot cannot tell what a stale table was built from, so every property
	// counts as changed (a job left by a stopped kernel keeps its own set).
	err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, lockKey); err != nil {
			return err
		}
		stale, err := objects.Generate(ctx, tx, st.snapshots())
		if err != nil {
			return err
		}
		return objects.RecordRebuilds(ctx, tx, stale, nil)
	})
	if err != nil {
		return nil, fmt.Errorf("ontology declarations: %w", err)
	}
	o.cur.Store(st)
	if err := o.afterDeclarations(ctx); err != nil {
		return nil, fmt.Errorf("ontology declarations: %w", err)
	}
	return o, nil
}

// snapshots lists the base and every namespace snapshot of a generation.
func (st *state) snapshots() []*domain.OntologySnapshot {
	out := []*domain.OntologySnapshot{st.base}
	for _, s := range st.ns {
		out = append(out, s)
	}
	return out
}

// row is one persisted version.
type row struct {
	version   int64
	namespace string
	doc       domain.OntologyDoc
	// createdAt is when the version was written: from then on it was in
	// force (DeclarationsAt).
	createdAt time.Time
	author    string
	// pack is the package version the row was installed from; zero when
	// none (ADR-0172 D11, migration 0089).
	pack domain.PackRef
}

// seedAndRead appends the seed as a base row when it changed and returns every
// row (base rows included, in version order) and the current base version.
func (o *Ontology) seedAndRead(ctx context.Context) ([]row, int64, error) {
	tx, err := o.pool.Begin(ctx)
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, lockKey); err != nil {
		return nil, 0, err
	}
	all, err := readRows(ctx, tx)
	if err != nil {
		return nil, 0, err
	}
	var lastBase *row
	var maxVersion int64
	for i := range all {
		maxVersion = max(maxVersion, all[i].version)
		if all[i].namespace == domain.OntologyBaseNamespace {
			lastBase = &all[i]
		}
	}
	// The boot declarations are not stamped (StampNewNumberAggregation): they
	// live in code and config, whose author states an aggregation explicitly,
	// and stamping them would make the same code read differently on a fresh
	// and an upgraded database (ADR-0149 D2 "nothing changes for existing
	// deployments"). A boot number without an aggregation reads additive.
	want, err := o.seed.Canonical()
	if err != nil {
		return nil, 0, err
	}
	baseVersion := int64(0)
	if lastBase != nil {
		have, err := lastBase.doc.Canonical()
		if err != nil {
			return nil, 0, err
		}
		if string(have) == string(want) {
			baseVersion = lastBase.version
		}
	}
	if baseVersion == 0 {
		baseVersion = maxVersion + 1
		at, err := insertRow(ctx, tx, baseVersion, domain.OntologyBaseNamespace, o.seed, BootAuthor, domain.PackRef{})
		if err != nil {
			return nil, 0, err
		}
		all = append(all, row{version: baseVersion, namespace: domain.OntologyBaseNamespace, doc: o.seed, createdAt: at, author: BootAuthor})
	}
	return all, baseVersion, tx.Commit(ctx)
}

func readRows(ctx context.Context, q pgx.Tx) ([]row, error) {
	rs, err := q.Query(ctx, `SELECT version, namespace, declarations, created_at, author, COALESCE(pack, '')
		FROM ontology_declarations ORDER BY version`)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	var out []row
	for rs.Next() {
		var r row
		var raw []byte
		var pack string
		if err := rs.Scan(&r.version, &r.namespace, &raw, &r.createdAt, &r.author, &pack); err != nil {
			return nil, err
		}
		r.createdAt = r.createdAt.UTC()
		if pack != "" {
			p, err := domain.ParsePackRef(pack)
			if err != nil { // the column's check admits only this shape
				return nil, fmt.Errorf("version %d: %w", r.version, err)
			}
			r.pack = p
		}
		if err := json.Unmarshal(raw, &r.doc); err != nil {
			return nil, fmt.Errorf("version %d: %w", r.version, err)
		}
		out = append(out, r)
	}
	return out, rs.Err()
}

// insertRow appends one version and returns its created_at. A zero pack is
// stored as NULL (not from a package).
func insertRow(ctx context.Context, tx pgx.Tx, version int64, namespace string, doc domain.OntologyDoc, author string, pack domain.PackRef) (time.Time, error) {
	raw, err := json.Marshal(doc)
	if err != nil {
		return time.Time{}, err
	}
	var packCol *string
	if !pack.IsZero() {
		s := pack.String()
		packCol = &s
	}
	var at time.Time
	err = tx.QueryRow(ctx, `INSERT INTO ontology_declarations (version, namespace, declarations, author, pack)
		VALUES ($1, $2, $3, $4, $5) RETURNING created_at`, version, namespace, raw, author, packCol).Scan(&at)
	return at.UTC(), err
}

// build replays rows over the seed: a namespace's snapshot is the seed overlaid
// by its rows in version order, at the higher of the base version and its last row.
func build(seed domain.OntologyDoc, baseVersion int64, rows []row, authorities []domain.ResolutionAuthority) (*state, error) {
	base, err := domain.NewOntologySnapshot(domain.OntologyBaseNamespace, baseVersion, seed, authorities)
	if err != nil {
		return nil, err
	}
	docs := map[string]domain.OntologyDoc{}
	versions := map[string]int64{}
	for _, r := range rows {
		d, ok := docs[r.namespace]
		if !ok {
			d = seed
		}
		docs[r.namespace] = d.Overlay(r.doc)
		versions[r.namespace] = max(baseVersion, r.version)
	}
	st := &state{base: base, ns: map[string]*domain.OntologySnapshot{}}
	for ns, d := range docs {
		snap, err := domain.NewOntologySnapshot(ns, versions[ns], d, authorities)
		if err != nil {
			return nil, fmt.Errorf("ontology declarations of namespace %q no longer validate over the boot declarations "+
				"(fix the conflicting kind or relation in code or config): %w", ns, err)
		}
		st.ns[ns] = snap
	}
	return st, nil
}

func orDefault(ns string) string {
	if ns == "" {
		return DefaultNamespace
	}
	return ns
}

// Current returns namespace's snapshot: its own declarations, or the base when
// it has none. Never nil after Load.
func (o *Ontology) Current(namespace string) *domain.OntologySnapshot {
	st := o.cur.Load()
	if s, ok := st.ns[orDefault(namespace)]; ok {
		return s
	}
	return st.base
}

// KindsFor implements domain.KindSource.
func (o *Ontology) KindsFor(namespace string) *domain.KindRegistry {
	return o.Current(namespace).Kinds
}

// RelationsFor implements domain.RelationSource.
func (o *Ontology) RelationsFor(namespace string) *domain.RelationRegistry {
	return o.Current(namespace).Relations
}

// pastKey names one historical snapshot: the base row and the namespace's last
// row it was built from (0 when the namespace had none). The table is
// append-only, so a key always names the same rows.
type pastKey struct {
	ns           string
	base, nsLast int64
}

// DeclarationsAt implements domain.DeclarationHistory: namespace's snapshot as
// it was in force at at — the latest base row recorded by then overlaid by the
// namespace's rows recorded by then, in version order (the overlay build()
// does over the current rows). A version is in force from its created_at on.
// When nothing was recorded after at, the answer is Current. A time before the
// first recorded row answers the earliest base row (nothing older exists).
//
// The rows are this process's loaded generation, as for Current: an as-of
// answer and a current answer of the same kernel agree on what was declared.
// A historical overlay that no longer validates (it validated when written,
// so only a registry constructor tightened since can refuse it) answers the
// current snapshot, logged — the answer states that DeclVersion, so it never
// claims declarations it was not computed under.
func (o *Ontology) DeclarationsAt(namespace string, at time.Time) *domain.OntologySnapshot {
	ns := orDefault(namespace)
	st := o.cur.Load()
	var base *row
	var first *row
	var inForce []row
	var nsLastAll int64
	for i := range st.rows {
		r := &st.rows[i]
		switch r.namespace {
		case domain.OntologyBaseNamespace:
			if first == nil {
				first = r
			}
			if !r.createdAt.After(at) {
				base = r
			}
		case ns:
			nsLastAll = r.version
			if !r.createdAt.After(at) {
				inForce = append(inForce, *r)
			}
		}
	}
	if base == nil {
		base = first
	}
	if base == nil { // no rows loaded (not built by Load): nothing to replay
		return o.Current(ns)
	}
	key := pastKey{ns: ns, base: base.version}
	if len(inForce) > 0 {
		key.nsLast = inForce[len(inForce)-1].version
	}
	if key.base == st.base.Version && key.nsLast == nsLastAll {
		return o.Current(ns)
	}
	if v, ok := o.past.Load(key); ok {
		return v.(*domain.OntologySnapshot)
	}
	snapNS, version, doc := domain.OntologyBaseNamespace, base.version, base.doc
	if len(inForce) > 0 {
		snapNS = ns
		for _, r := range inForce {
			doc = doc.Overlay(r.doc)
		}
		version = max(base.version, key.nsLast)
	}
	snap, err := domain.NewOntologySnapshot(snapNS, version, doc, o.authorities)
	if err != nil {
		slog.Warn("ontology: the declarations in force at the as-of time no longer validate; answering under the current ones",
			"namespace", ns, "at", at, "version", version, "error", err)
		return o.Current(ns)
	}
	v, _ := o.past.LoadOrStore(key, snap)
	return v.(*domain.OntologySnapshot)
}

// Apply proposes change (specs to add, or to replace by name) to namespace's
// declarations. It always returns the classification. A breaking change, a
// change whose result does not validate, or one raced by another writer is
// refused with domain.ErrOntologyChangeRefused and applies nothing. Otherwise,
// unless dryRun, the change is appended as a new version and the namespace's
// snapshot is swapped: the next write validates against it, with no restart.
// A tightening applies to new writes only; existing rows are reported by
// Violations, never rejected.
func (o *Ontology) Apply(ctx context.Context, namespace string, change domain.OntologyDoc, author string, dryRun bool) (domain.OntologyApplyResult, error) {
	return o.apply(ctx, namespace, change, author, dryRun, nil)
}

// applyCheck is an extra precondition on the snapshot a change is classified
// against, evaluated under the same lock as the classification and the write
// (an approved draft's "still classifies as drafted", drafts.go). A non-nil
// error refuses the change before anything else is decided.
type applyCheck func(cur *domain.OntologySnapshot, changes []domain.OntologyChange) error

// apply is Apply with an optional check: one body, so a draft's apply runs the
// same classification, breaking refusal, validation and write as an operator's.
func (o *Ontology) apply(ctx context.Context, namespace string, change domain.OntologyDoc, author string, dryRun bool, check applyCheck) (domain.OntologyApplyResult, error) {
	return o.applyAs(ctx, namespace, change, author, domain.PackRef{}, dryRun, check)
}

// ApplyFromPackage implements domain.OntologyPackages: Apply, with the package
// version recorded on the declarations version it writes (ADR-0172 D3, D11).
// A malformed or zero pack is refused before anything is classified.
func (o *Ontology) ApplyFromPackage(ctx context.Context, namespace string, change domain.OntologyDoc, author string, pack domain.PackRef, dryRun bool) (domain.OntologyApplyResult, error) {
	if err := pack.Validate(); err != nil {
		return domain.OntologyApplyResult{}, fmt.Errorf("%w: %w", domain.ErrOntologyChangeRefused, err)
	}
	return o.applyAs(ctx, namespace, change, author, pack, dryRun, nil)
}

// applyAs is the one body of every declarations change; pack is the change's
// package provenance, zero when it is not from a package.
func (o *Ontology) applyAs(ctx context.Context, namespace string, change domain.OntologyDoc, author string, pack domain.PackRef, dryRun bool, check applyCheck) (domain.OntologyApplyResult, error) {
	ns := orDefault(namespace)
	if ns == domain.OntologyBaseNamespace {
		return domain.OntologyApplyResult{}, fmt.Errorf("%w: namespace %q holds the boot declarations; "+
			"they change in code or config", domain.ErrOntologyChangeRefused, ns)
	}
	if strings.TrimSpace(author) == "" {
		return domain.OntologyApplyResult{}, fmt.Errorf("%w: an author is required", domain.ErrOntologyChangeRefused)
	}
	if err := domain.ValidateAnnotations(change, o.annotations); err != nil {
		return domain.OntologyApplyResult{}, fmt.Errorf("%w: %w", domain.ErrOntologyChangeRefused, err)
	}
	o.mu.Lock()
	defer o.mu.Unlock()

	cur := o.Current(ns)
	// ADR-0187 D2, D6 (ENG-3132): the kernel stamps every annotation's scan
	// verdict and approval; a dangerous text refuses the change.
	change, notes := domain.StampAnnotations(cur.Doc, change, author, time.Now(), scanAnnotation)
	if bad := domain.DangerousAnnotations(notes); len(bad) > 0 {
		lines := make([]string, len(bad))
		for i, n := range bad {
			lines[i] = n.String()
		}
		return domain.OntologyApplyResult{}, fmt.Errorf("%w: an annotation failed the content scan: %s",
			domain.ErrOntologyChangeRefused, strings.Join(lines, "; "))
	}
	// A number property this change declares for the first time without an
	// aggregation is non_additive (ADR-0161 D1); what is stored is the stamped
	// change, so the declaration says it.
	change = domain.StampNewNumberAggregation(cur.Doc, change)
	next := cur.Doc.Overlay(change)
	populated, err := o.populated(ctx, ns, cur.Doc, next)
	if err != nil {
		return domain.OntologyApplyResult{}, fmt.Errorf("ontology change: checking which properties have stored values: %w", err)
	}
	changes := domain.ClassifyOntologyChangeWith(cur.Doc, next, populated)
	res := domain.OntologyApplyResult{Namespace: ns, Version: cur.Version,
		Class: domain.MaxChangeClass(changes), Changes: changes}
	for _, n := range notes {
		res.Notes = append(res.Notes, "content scan "+n.String()+": not shown to agents")
	}
	res.Notes = append(res.Notes, domain.SynonymCollisions(next, change)...)
	if check != nil {
		if err := check(cur, changes); err != nil {
			return res, fmt.Errorf("%w: %w", domain.ErrOntologyChangeRefused, err)
		}
	}
	if len(changes) == 0 {
		return res, nil
	}
	if res.Class == domain.ChangeBreaking {
		return res, fmt.Errorf("%w: breaking changes need an explicit migration, which this API does not take: %s",
			domain.ErrOntologyChangeRefused, describe(changes, domain.ChangeBreaking))
	}
	if _, err := domain.NewOntologySnapshot(ns, 0, next, o.authorities); err != nil {
		return res, fmt.Errorf("%w: %w", domain.ErrOntologyChangeRefused, err)
	}
	if dryRun {
		return res, nil
	}

	tx, err := o.pool.Begin(ctx)
	if err != nil {
		return res, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, lockKey); err != nil {
		return res, err
	}
	var latest, maxVersion int64
	if err := tx.QueryRow(ctx, `
		SELECT COALESCE(MAX(version) FILTER (WHERE namespace = ANY($1)), 0), COALESCE(MAX(version), 0)
		FROM ontology_declarations`, []string{domain.OntologyBaseNamespace, ns}).Scan(&latest, &maxVersion); err != nil {
		return res, err
	}
	if latest != cur.Version {
		return res, fmt.Errorf("%w: namespace %q is at version %d in the database but %d in this kernel "+
			"(changed by another process); restart to reload", domain.ErrOntologyChangeRefused, ns, latest, cur.Version)
	}
	version := maxVersion + 1
	createdAt, err := insertRow(ctx, tx, version, ns, change, author, pack)
	if err != nil {
		return res, err
	}
	snap, err := domain.NewOntologySnapshot(ns, version, next, o.authorities)
	if err != nil {
		return res, err // validated above; unreachable
	}
	// The object tables' DDL commits with the change (ADR-0149 D3), before the
	// new snapshot is installed, so a write validated against it always finds
	// its table; so do the rebuild jobs of the tables it made stale, naming
	// the properties whose stored values the walk may still change (ENG-1114).
	prev := o.cur.Load()
	nextState := prev.with(ns, snap)
	stale, err := objects.Generate(ctx, tx, nextState.snapshots())
	if err != nil {
		return res, err
	}
	if err := objects.RecordRebuilds(ctx, tx, stale, changedProperties(prev, nextState, stale)); err != nil {
		return res, err
	}
	if err := tx.Commit(ctx); err != nil {
		return res, err
	}
	o.swap(ns, snap, row{version: version, namespace: ns, doc: change, createdAt: createdAt, author: author, pack: pack})
	res.Version, res.Applied = version, true
	if err := o.afterDeclarations(ctx); err != nil {
		// The change is applied; its rebuild job stays recorded and resumes
		// at the next boot (or the next change's walk).
		return res, fmt.Errorf("ontology change applied as version %d, but rebuilding the object tables failed "+
			"(the job resumes at the next boot): %w", version, err)
	}
	return res, nil
}

// populated answers ClassifyOntologyChangeWith's "does this property have
// stored values?" for the predicates whose temporal, origin or quantity the
// change alters (domain.MeaningDimensionsChanged) — the only ones the answer
// matters for. A property has values when an observation about an object of
// the kind (entity id stem = the kind's prefix) carries it, or a knowledge
// item of the kind does. Retired and superseded rows count: they are stored
// values a re-interpretation would change.
func (o *Ontology) populated(ctx context.Context, ns string, cur, next domain.OntologyDoc) (domain.PopulatedFunc, error) {
	if o.pool == nil {
		return nil, nil // no store to ask (a database-free test build): every property counts as populated
	}
	curKinds := map[string]domain.KindSpec{}
	for _, k := range cur.Kinds {
		curKinds[k.Kind] = k
	}
	has := map[[2]string]bool{}
	for _, k := range next.Kinds {
		old, ok := curKinds[k.Kind]
		if !ok {
			continue
		}
		for p, nv := range k.Predicates {
			ov, ok := old.Predicates[p]
			if !ok || !domain.MeaningDimensionsChanged(ov, nv) {
				continue
			}
			var yes bool
			if err := o.pool.QueryRow(ctx, `SELECT
				EXISTS (SELECT 1 FROM observations WHERE namespace_id = $1 AND predicate = $3
					AND entity_id LIKE $2 ESCAPE '!')
				OR EXISTS (SELECT 1 FROM knowledge_items ki JOIN statement_values sv ON sv.item_id = ki.id
					WHERE ki.namespace_id = $1 AND ki.kind = $4 AND sv.predicate = $3)`,
				ns, likePrefix(k.ObjectPrefix())+"/%", p, k.Kind).Scan(&yes); err != nil {
				return nil, err
			}
			has[[2]string{k.Kind, p}] = yes
		}
	}
	return func(kind, pred string) bool { return has[[2]string{kind, pred}] }, nil
}

// likePrefix escapes LIKE's metacharacters in an id stem (escape character "!").
func likePrefix(s string) string {
	return strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(s)
}

// swap installs snap as namespace's snapshot and appends the row it was
// written as: the one mutation of in-memory state, a copy-on-write behind one
// atomic store.
func (o *Ontology) swap(ns string, snap *domain.OntologySnapshot, r row) {
	next := o.cur.Load().with(ns, snap)
	next.rows = append(slices.Clip(next.rows), r)
	o.cur.Store(next)
}

// with is a copy of st with namespace ns's snapshot replaced by snap.
func (st *state) with(ns string, snap *domain.OntologySnapshot) *state {
	next := &state{base: st.base, ns: make(map[string]*domain.OntologySnapshot, len(st.ns)+1), rows: st.rows}
	for k, v := range st.ns {
		next.ns[k] = v
	}
	next.ns[ns] = snap
	return next
}

func describe(changes []domain.OntologyChange, class domain.OntologyChangeClass) string {
	var parts []string
	for _, c := range changes {
		if c.Class == class {
			parts = append(parts, c.Subject+": "+c.Detail)
		}
	}
	return strings.Join(parts, "; ")
}

// errNilScope refuses a violations read with no access predicate (fail closed).
var errNilScope = errors.New("ontology violations: no access predicate")

// scanAnnotation is the kernel's content scanner over annotation text
// (ADR-0139 D13's scanner; ADR-0187 D6).
func scanAnnotation(text string) (string, []string) {
	r := contentscan.Scan(text)
	return string(r.Verdict), r.FindingStrings()
}
