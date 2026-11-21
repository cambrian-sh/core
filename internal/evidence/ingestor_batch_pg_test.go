package evidence_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/evidence"
	"github.com/cambrian-sh/core/internal/infrastructure/postgres"
	"github.com/cambrian-sh/core/internal/testing/pgscratch"
)

// ENG-2414 / ADR-0162 D1 / ADR-0173 D2: the batch form of the evidence
// ingestor, against the real Postgres store. The batch must write exactly what
// the same deliveries preserved one at a time write — rows, revision links,
// inherited labels, outbox items, dedup answers, erasure refusals — with every
// row committed in one transaction, and nothing at all when the batch fails.

type batchPg struct {
	pool   *pgxpool.Pool
	store  *postgres.PgEvidenceStore
	ingest *evidence.Ingestor
	ctx    context.Context
	nonce  string
}

func newBatchPg(t *testing.T) *batchPg {
	t.Helper()
	dsn, _ := pgscratch.Migrated(t)
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	store := postgres.NewPgEvidenceStore(pool)
	ing, err := evidence.NewIngestor(evidence.NewTestBlobs(), store)
	if err != nil {
		t.Fatal(err)
	}
	if !ing.CanBatch() {
		t.Fatal("the Postgres evidence store must batch")
	}
	h := &batchPg{pool: pool, store: store, ingest: ing, ctx: ctx, nonce: fmt.Sprintf("%d", time.Now().UnixNano())}
	t.Cleanup(func() {
		like := "batchpg:" + h.nonce + ":%"
		for _, q := range []string{
			`DELETE FROM evidence_outbox WHERE evidence_id IN (SELECT id FROM evidence WHERE source_id LIKE $1)`,
			`DELETE FROM evidence WHERE source_id LIKE $1 AND derived_from IS NOT NULL`,
			`DELETE FROM evidence WHERE source_id LIKE $1`,
			`DELETE FROM memory_erasures WHERE request_id LIKE $1`,
		} {
			if _, err := pool.Exec(context.Background(), q, like); err != nil {
				t.Logf("cleanup: %v", err)
			}
		}
	})
	return h
}

// erase writes the erasure tombstone of a source key (ADR-0137 D5) as an
// erase would: a request and a target keyed by the document id.
func (h *batchPg) erase(t *testing.T, key string) {
	t.Helper()
	req := "batchpg:" + h.nonce + ":erase:" + key
	if _, err := h.pool.Exec(h.ctx, `INSERT INTO memory_erasures (request_id, principal, principal_kind, reason_code, status)
		VALUES ($1, 'system:kernel', 'kernel', 'test', 'complete')`, req); err != nil {
		t.Fatal(err)
	}
	if _, err := h.pool.Exec(h.ctx, `INSERT INTO memory_erasure_targets (request_id, target_kind, target_id, document_id, erased_at)
		VALUES ($1, 'document', $2, $2, now())`, req, key); err != nil {
		t.Fatal(err)
	}
}

// step is one delivery of the scenario. revise asks for the ChainRevisions
// lookup (ADR-0147 D7: revises the latest row of the key when its revision
// differs); parent names the step whose evidence this one was derived from.
type step struct {
	key, rev string
	parent   int // index+1 of the parent step, 0 = none
	tags     []string
	parties  []string
	revise   bool
}

type outcome struct {
	inserted bool
	erased   bool
	failed   bool
}

// scenario is the deliveries both arms preserve, in order: two keys, a new
// revision of the first (chained to the latest), a replay of an old revision
// (deduplicated), a derived delivery of a row written in the same run, an
// erased source refused, and a delivery after the refusal.
func scenario() []step {
	return []step{
		{key: "k1", rev: "r1", tags: []string{"ops"}, parties: []string{"cust:1"}, revise: true},
		{key: "k2", rev: "r1", tags: []string{"fin"}, revise: true},
		{key: "k1", rev: "r2", tags: []string{"ops"}, parties: []string{"cust:1"}, revise: true},
		{key: "k1", rev: "r1", tags: []string{"ops"}, parties: []string{"cust:1"}, revise: true},
		{key: "k3", rev: "r1", parent: 2},
		{key: "k4", rev: "r1", revise: true}, // erased
		{key: "k5", rev: "r1", revise: true},
		{key: "k1", rev: "r3", tags: []string{"ops"}, revise: true},
	}
}

// run preserves the scenario under sourceID with the given latest/ingest pair
// (the store's own, or one batch's), the way ChainRevisions and a derived fetch
// call the ingestor.
func run(ctx context.Context, arm, sourceID string, steps []step,
	latest func(ctx context.Context, ns, src, key string) (*domain.Evidence, error),
	ingest func(ctx context.Context, raw domain.RawEvidence) (domain.EvidenceID, bool, error),
) ([]domain.EvidenceID, []outcome, error) {
	ids := make([]domain.EvidenceID, len(steps))
	outs := make([]outcome, len(steps))
	for i, s := range steps {
		raw := domain.RawEvidence{
			SourceID: sourceID, SourceKey: arm + s.key, SourceRevision: s.rev,
			Bytes:          []byte(fmt.Sprintf(`{"key":%q,"rev":%q}`, s.key, s.rev)),
			Classification: s.tags, Parties: s.parties,
		}
		if s.parent > 0 {
			raw.DerivedFrom = ids[s.parent-1]
		}
		if s.revise {
			prev, err := latest(ctx, "", sourceID, raw.SourceKey)
			if err != nil {
				return nil, nil, err
			}
			if prev != nil && prev.SourceRevision != raw.SourceRevision {
				raw.RevisesID = prev.ID
			}
		}
		id, inserted, err := ingest(ctx, raw)
		switch {
		case errors.Is(err, domain.ErrSourceErased):
			outs[i] = outcome{erased: true}
		case err != nil:
			outs[i] = outcome{failed: true}
		default:
			ids[i], outs[i] = id, outcome{inserted: inserted}
		}
	}
	return ids, outs, nil
}

// archived is one evidence row with every id replaced by what it points at, so
// two arms can be compared.
type archived struct {
	Key, Rev, Revises, Derived string
	Tags, Parties              []string
	Outbox                     int
}

func (h *batchPg) archive(t *testing.T, sourceID, arm string) []archived {
	t.Helper()
	rows, err := h.pool.Query(h.ctx, `
		SELECT e.source_key, (CASE WHEN octet_length(e.source_revision_key) > 0 THEN encode(e.source_revision_key, 'hex') ELSE e.source_revision END), coalesce(r.source_key || '@' || (CASE WHEN octet_length(r.source_revision_key) > 0 THEN encode(r.source_revision_key, 'hex') ELSE r.source_revision END), ''),
		       coalesce(d.source_key || '@' || (CASE WHEN octet_length(d.source_revision_key) > 0 THEN encode(d.source_revision_key, 'hex') ELSE d.source_revision END), ''), e.classification, e.parties,
		       (SELECT count(*) FROM evidence_outbox o WHERE o.evidence_id = e.id)
		FROM evidence e
		LEFT JOIN evidence r ON r.id = e.revises_id
		LEFT JOIN evidence d ON d.id = e.derived_from
		WHERE e.source_id = $1
		ORDER BY e.ingested_at, e.source_key, e.source_revision`, sourceID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []archived
	for rows.Next() {
		var a archived
		if err := rows.Scan(&a.Key, &a.Rev, &a.Revises, &a.Derived, &a.Tags, &a.Parties, &a.Outbox); err != nil {
			t.Fatal(err)
		}
		a.Key = strings.TrimPrefix(a.Key, arm)
		a.Revises = strings.TrimPrefix(a.Revises, arm)
		a.Derived = strings.TrimPrefix(a.Derived, arm)
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestPg_IngestBatchEqualsPerDelivery is the differential gate: one batch
// writes what per-delivery Ingest writes.
func TestPg_IngestBatchEqualsPerDelivery(t *testing.T) {
	h := newBatchPg(t)
	steps := scenario()
	// Origin before the erase: the erased key's delivery is a replay of
	// something accepted before it was erased (ADR-0137 D5).
	origin := time.Now().Add(-time.Hour)
	ctx := domain.WithIngestOrigin(h.ctx, origin)
	h.erase(t, "one:k4")
	h.erase(t, "bat:k4")

	srcOne := "batchpg:" + h.nonce + ":one"
	_, oneOut, err := run(ctx, "one:", srcOne, steps, h.store.LatestBySourceKey, h.ingest.Ingest)
	if err != nil {
		t.Fatal(err)
	}

	srcBat := "batchpg:" + h.nonce + ":bat"
	var batOut []outcome
	var inTx int
	err = h.ingest.IngestBatch(ctx, func(ctx context.Context, b domain.EvidenceBatch) error {
		var err error
		_, batOut, err = run(ctx, "bat:", srcBat, steps, b.LatestBySourceKey, b.Ingest)
		if err != nil {
			return err
		}
		// The caller's own statements run in the same transaction and see its rows.
		return b.Query(ctx, `SELECT count(*) FROM evidence WHERE source_id = $1`, []any{srcBat},
			func(scan func(dest ...any) error) error { return scan(&inTx) })
	})
	if err != nil {
		t.Fatalf("batch: %v", err)
	}

	if !reflect.DeepEqual(oneOut, batOut) {
		t.Fatalf("outcomes differ\n per delivery: %+v\n batch:        %+v", oneOut, batOut)
	}
	want := []outcome{{inserted: true}, {inserted: true}, {inserted: true}, {inserted: false}, {inserted: true},
		{erased: true}, {inserted: true}, {inserted: true}}
	if !reflect.DeepEqual(batOut, want) {
		t.Fatalf("outcomes: got %+v, want %+v", batOut, want)
	}
	one, bat := h.archive(t, srcOne, "one:"), h.archive(t, srcBat, "bat:")
	if !reflect.DeepEqual(one, bat) {
		t.Fatalf("archives differ\n per delivery: %+v\n batch:        %+v", one, bat)
	}
	if len(bat) != 6 || inTx != 6 {
		t.Fatalf("want 6 rows (in the transaction too), got %d (in tx %d): %+v", len(bat), inTx, bat)
	}
	// The chain: k1@r2 revises k1@r1, k1@r3 revises k1@r2 (ingest order inside one
	// transaction), k3 inherits k2's labels, every new row has one outbox item.
	byKey := map[string]archived{}
	for _, a := range bat {
		byKey[a.Key+"@"+a.Rev] = a
		if a.Outbox != 1 {
			t.Fatalf("row %s@%s has %d outbox items, want 1", a.Key, a.Rev, a.Outbox)
		}
	}
	if byKey["k1@r2"].Revises != "k1@r1" || byKey["k1@r3"].Revises != "k1@r2" {
		t.Fatalf("revision chain inside the batch: %+v", bat)
	}
	if k3 := byKey["k3@r1"]; k3.Derived != "k2@r1" || !reflect.DeepEqual(k3.Tags, []string{"fin"}) {
		t.Fatalf("derived row inside the batch: %+v", k3)
	}
	latest, err := h.store.LatestBySourceKey(h.ctx, "", srcBat, "bat:k1")
	if err != nil || latest == nil || latest.SourceRevision != "r3" {
		t.Fatalf("latest of k1 after the batch: %+v %v", latest, err)
	}
}

// TestPg_IngestBatchRollsBackWhole is the crash-mid-batch half (ADR-0173 G2 at
// admission): a batch that fails after some deliveries leaves no row and no
// outbox item — the page is simply admitted again.
func TestPg_IngestBatchRollsBackWhole(t *testing.T) {
	h := newBatchPg(t)
	src := "batchpg:" + h.nonce + ":crash"
	boom := errors.New("crash after two deliveries")
	err := h.ingest.IngestBatch(h.ctx, func(ctx context.Context, b domain.EvidenceBatch) error {
		for _, k := range []string{"a", "b"} {
			if _, inserted, err := b.Ingest(ctx, domain.RawEvidence{SourceID: src, SourceKey: k, SourceRevision: "r1", Bytes: []byte(k)}); err != nil || !inserted {
				return fmt.Errorf("ingest %s: inserted=%v err=%v", k, inserted, err)
			}
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("want the batch's own error, got %v", err)
	}
	var n int
	if err := h.pool.QueryRow(h.ctx, `SELECT count(*) FROM evidence WHERE source_id = $1`, src).Scan(&n); err != nil || n != 0 {
		t.Fatalf("a rolled-back batch left %d row(s) (%v)", n, err)
	}
	// Admitted again: everything lands, as a first admission would.
	err = h.ingest.IngestBatch(h.ctx, func(ctx context.Context, b domain.EvidenceBatch) error {
		for _, k := range []string{"a", "b"} {
			if _, inserted, err := b.Ingest(ctx, domain.RawEvidence{SourceID: src, SourceKey: k, SourceRevision: "r1", Bytes: []byte(k)}); err != nil || !inserted {
				return fmt.Errorf("ingest %s again: inserted=%v err=%v", k, inserted, err)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.pool.QueryRow(h.ctx, `SELECT count(*) FROM evidence_outbox o JOIN evidence e ON e.id = o.evidence_id WHERE e.source_id = $1`, src).Scan(&n); err != nil || n != 2 {
		t.Fatalf("outbox after the second admission: %d (%v)", n, err)
	}
}

// runMany preserves the scenario's steps (none derived) through one IngestMany
// call, planned the way a page admission plans it (ADR-0173 D2): the newest row
// per key and the revisions the archive holds are read up front, each record's
// id is named before the write, and an earlier record of the call counts as the
// latest of its key — so a record revises one written in the same call.
func runMany(ctx context.Context, b domain.EvidenceBatch, arm, sourceID string, steps []step) ([]outcome, error) {
	raws := make([]domain.RawEvidence, len(steps))
	keys := make([]domain.EvidenceSourceKey, len(steps))
	revs := make([]domain.EvidenceSourceRevision, len(steps))
	for i, s := range steps {
		raws[i] = domain.RawEvidence{
			SourceID: sourceID, SourceKey: arm + s.key, SourceRevision: s.rev,
			Bytes:          []byte(fmt.Sprintf(`{"key":%q,"rev":%q}`, s.key, s.rev)),
			Classification: s.tags, Parties: s.parties,
		}
		keys[i] = domain.EvidenceSourceKey{SourceID: sourceID, SourceKey: raws[i].SourceKey}
		revs[i] = domain.EvidenceSourceRevision{SourceID: sourceID, SourceKey: raws[i].SourceKey, SourceRevision: s.rev}
	}
	latestRows, err := b.LatestBySourceKeys(ctx, keys)
	if err != nil {
		return nil, err
	}
	held, err := b.Revisions(ctx, revs)
	if err != nil {
		return nil, err
	}
	latest := map[string]*domain.Evidence{}
	for i, ev := range latestRows {
		if _, seen := latest[keys[i].SourceKey]; !seen {
			latest[keys[i].SourceKey] = ev
		}
	}
	written := map[string]bool{}
	for i, s := range steps {
		raw := &raws[i]
		if s.revise {
			if prev := latest[raw.SourceKey]; prev != nil && prev.SourceRevision != raw.SourceRevision {
				raw.RevisesID = prev.ID
			}
		}
		triple := raw.SourceKey + "@" + raw.SourceRevision
		if held[i] == "" && !written[triple] {
			raw.ID = domain.NewEvidenceID()
			written[triple] = true
			latest[raw.SourceKey] = &domain.Evidence{ID: raw.ID, SourceRevision: raw.SourceRevision}
		}
	}
	res, err := b.IngestMany(ctx, raws)
	if err != nil {
		return nil, err
	}
	outs := make([]outcome, len(steps))
	for i, r := range res {
		switch {
		case errors.Is(r.Err, domain.ErrSourceErased):
			outs[i] = outcome{erased: true}
		case r.Err != nil:
			outs[i] = outcome{failed: true}
		default:
			outs[i] = outcome{inserted: r.Inserted}
		}
	}
	return outs, nil
}

// TestPg_IngestManyEqualsPerDelivery is the set-wise differential gate
// (T-20261121-page-admission-writes-each-record-s-evidence): one IngestMany
// writes what per-delivery Ingest writes — rows, revision chain inside the
// call, dedup answers against the archive and against the call's own rows,
// erasure refusals, one outbox item per new row — and a second call over the
// same page is all replays.
func TestPg_IngestManyEqualsPerDelivery(t *testing.T) {
	h := newBatchPg(t)
	var steps []step
	for _, s := range scenario() {
		if s.parent == 0 {
			steps = append(steps, s)
		}
	}
	// A within-call replay of a revision written earlier in the same call.
	steps = append(steps, step{key: "k2", rev: "r1", tags: []string{"fin"}, revise: true})
	ctx := domain.WithIngestOrigin(h.ctx, time.Now().Add(-time.Hour))
	h.erase(t, "one:k4")
	h.erase(t, "many:k4")

	srcOne := "batchpg:" + h.nonce + ":one"
	_, oneOut, err := run(ctx, "one:", srcOne, steps, h.store.LatestBySourceKey, h.ingest.Ingest)
	if err != nil {
		t.Fatal(err)
	}
	srcMany := "batchpg:" + h.nonce + ":many"
	var manyOut []outcome
	if err := h.ingest.IngestBatch(ctx, func(ctx context.Context, b domain.EvidenceBatch) error {
		manyOut, err = runMany(ctx, b, "many:", srcMany, steps)
		return err
	}); err != nil {
		t.Fatalf("batch: %v", err)
	}
	if !reflect.DeepEqual(oneOut, manyOut) {
		t.Fatalf("outcomes differ\n per delivery: %+v\n many:         %+v", oneOut, manyOut)
	}
	one, many := h.archive(t, srcOne, "one:"), h.archive(t, srcMany, "many:")
	if !reflect.DeepEqual(one, many) {
		t.Fatalf("archives differ\n per delivery: %+v\n many:         %+v", one, many)
	}
	latest, err := h.store.LatestBySourceKey(h.ctx, "", srcMany, "many:k1")
	if err != nil || latest == nil || latest.SourceRevision != "r3" {
		t.Fatalf("latest of k1 after IngestMany: %+v %v", latest, err)
	}
	// The same page again: every record is a replay answering the archived id.
	if err := h.ingest.IngestBatch(ctx, func(ctx context.Context, b domain.EvidenceBatch) error {
		again, err := runMany(ctx, b, "many:", srcMany, steps)
		if err != nil {
			return err
		}
		for i, o := range again {
			if o.inserted {
				return fmt.Errorf("step %d inserted again", i)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if again := h.archive(t, srcMany, "many:"); !reflect.DeepEqual(again, many) {
		t.Fatalf("a replayed page changed the archive: %+v", again)
	}
}

// TestPg_IngestManyRollsBackWhole: a batch that fails after its IngestMany
// leaves no evidence row and no outbox item.
func TestPg_IngestManyRollsBackWhole(t *testing.T) {
	h := newBatchPg(t)
	src := "batchpg:" + h.nonce + ":crashmany"
	boom := errors.New("crash after the page's rows")
	err := h.ingest.IngestBatch(h.ctx, func(ctx context.Context, b domain.EvidenceBatch) error {
		res, err := b.IngestMany(ctx, []domain.RawEvidence{
			{SourceID: src, SourceKey: "a", SourceRevision: "r1", Bytes: []byte("a")},
			{SourceID: src, SourceKey: "b", SourceRevision: "r1", Bytes: []byte("b")},
		})
		if err != nil {
			return err
		}
		for _, r := range res {
			if r.Err != nil || !r.Inserted {
				return fmt.Errorf("IngestMany: %+v", r)
			}
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("want the batch's own error, got %v", err)
	}
	var n int
	if err := h.pool.QueryRow(h.ctx, `SELECT count(*) FROM evidence WHERE source_id = $1`, src).Scan(&n); err != nil || n != 0 {
		t.Fatalf("a rolled-back batch left %d row(s) (%v)", n, err)
	}
	if err := h.pool.QueryRow(h.ctx, `SELECT count(*) FROM evidence_outbox o WHERE NOT EXISTS (SELECT 1 FROM evidence e WHERE e.id = o.evidence_id)`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("orphan outbox items: %d (%v)", n, err)
	}
}

// TestPg_IngestManyPutsAPageInOneBatch
// (T-20261121-a-history-fill-s-first-rows-wait-on-per-record): over a content
// store that batches, IngestMany puts the page's bodies with ONE PutMany and no
// per-record Put, and still answers and writes what per-delivery Ingest does.
func TestPg_IngestManyPutsAPageInOneBatch(t *testing.T) {
	h := newBatchPg(t)
	blobs, calls := evidence.NewTestBatchBlobs()
	ing, err := evidence.NewIngestor(blobs, h.store)
	if err != nil {
		t.Fatal(err)
	}
	var steps []step
	for _, s := range scenario() {
		if s.parent == 0 {
			steps = append(steps, s)
		}
	}
	ctx := domain.WithIngestOrigin(h.ctx, time.Now().Add(-time.Hour))
	h.erase(t, "one:k4")
	h.erase(t, "pm:k4")
	srcOne := "batchpg:" + h.nonce + ":one"
	_, oneOut, err := run(ctx, "one:", srcOne, steps, h.store.LatestBySourceKey, h.ingest.Ingest)
	if err != nil {
		t.Fatal(err)
	}
	srcPM := "batchpg:" + h.nonce + ":pm"
	var pmOut []outcome
	if err := ing.IngestBatch(ctx, func(ctx context.Context, b domain.EvidenceBatch) error {
		pmOut, err = runMany(ctx, b, "pm:", srcPM, steps)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(oneOut, pmOut) {
		t.Fatalf("outcomes differ\n per delivery: %+v\n PutMany:      %+v", oneOut, pmOut)
	}
	if one, pm := h.archive(t, srcOne, "one:"), h.archive(t, srcPM, "pm:"); !reflect.DeepEqual(one, pm) {
		t.Fatalf("archives differ\n per delivery: %+v\n PutMany:      %+v", one, pm)
	}
	if putMany, put := calls(); putMany != 1 || put != 0 {
		t.Fatalf("PutMany calls %d (want 1), Put calls %d (want 0)", putMany, put)
	}
}
