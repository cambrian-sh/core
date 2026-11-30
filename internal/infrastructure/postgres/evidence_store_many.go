package postgres

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/objects"
)

// Set-wise evidence writes for a page admitted as one batch (ADR-0173 D2,
// T-20261121-page-admission-writes-each-record-s-evidence). insertEvidence
// costs about five round trips per row (fence lock, tombstone read, insert,
// outbox, sometimes the replay lookup); a page of 500 then spends most of its
// transaction waiting on the network. InsertMany answers exactly what
// insertEvidence would for each row in slice order, in a handful of
// statements per page.

// evidenceRow holds one evidence row's stored forms (ADR-0147 D17 step 3).
type evidenceRow struct {
	idKey, ns, sourceID, sourceKey string
	revKey                         []byte
	revText                        string
	srcTime, ingested              *time.Time
	hashKey                        []byte
	hashText                       string
	contentBytes                   int64
	tags, parties                  []string
	cursor, traceID                string
	revises, derived               *string
}

// evidenceRowArgs renders ev in its stored forms; an id that is not a uuid
// evidence id (only a caller-supplied one can be) is refused, never rewritten.
func evidenceRowArgs(ev domain.Evidence) (evidenceRow, error) {
	id := ev.ID
	if id == "" {
		id = domain.NewEvidenceID()
	}
	idKey, err := domain.EvidenceStorageKey(id)
	if err != nil {
		return evidenceRow{}, fmt.Errorf("evidence insert: %w", err)
	}
	r := evidenceRow{idKey: idKey, ns: orDefaultNamespace(ev.NamespaceID), sourceID: ev.SourceID,
		sourceKey: ev.SourceKey, contentBytes: ev.ContentBytes, cursor: ev.Cursor, traceID: ev.TraceID}
	// ingested_at is the DATABASE's clock unless the caller supplies one, so every
	// "ingested before X" comparison against another database-stamped time (a
	// backfill's started_at, ADR-0147 D14) reads one clock
	// (T-20261113-a-reconciling-fill-is-reported-caught-up-before; owner option (a)).
	if !ev.IngestedAt.IsZero() {
		at := ev.IngestedAt
		r.ingested = &at
	}
	if !ev.SourceTime.IsZero() {
		st := ev.SourceTime
		r.srcTime = &st
	}
	if r.revises, err = optionalEvidenceKey(ev.RevisesID); err != nil {
		return evidenceRow{}, fmt.Errorf("evidence insert: revises_id: %w", err)
	}
	if r.derived, err = optionalEvidenceKey(ev.DerivedFrom); err != nil {
		return evidenceRow{}, fmt.Errorf("evidence insert: derived_from: %w", err)
	}
	r.revKey, r.revText = domain.SplitEvidenceDigest(ev.SourceRevision)
	r.hashKey, r.hashText = domain.SplitEvidenceDigest(string(ev.ContentHash))
	// Empty rather than NULL: both columns are NOT NULL, and "nobody is a party
	// to this" is the honest reading of a record whose source named none
	// (ADR-0121 D2).
	r.tags, r.parties = ev.Classification, ev.Parties
	if r.tags == nil {
		r.tags = []string{}
	}
	if r.parties == nil {
		r.parties = []string{}
	}
	return r, nil
}

// args are the 17 bound values of one row, in the INSERT's column order.
func (r evidenceRow) args() []any {
	return []any{r.idKey, r.ns, r.sourceID, r.sourceKey, r.revKey, r.revText,
		r.srcTime, r.ingested, r.hashKey, r.hashText, r.contentBytes, r.tags,
		r.parties, r.cursor, r.traceID, r.revises, r.derived}
}

// tripleKey is the replay key of a row as a map key.
func (r evidenceRow) tripleKey() string {
	return r.ns + "\x00" + r.sourceID + "\x00" + r.sourceKey + "\x00" + string(r.revKey) + "\x00" + r.revText
}

// insertManyChunk bounds the rows of one INSERT: 17 parameters a row stays
// well under Postgres's 65,535 bound parameters.
const insertManyChunk = 2000

// InsertMany implements domain.EvidenceTx (see there for the contract).
func (t *pgEvidenceTx) InsertMany(ctx context.Context, evs []domain.Evidence) ([]domain.EvidenceInsertResult, error) {
	return insertEvidenceMany(ctx, t.tx, evs)
}

// insertEvidenceMany is insertEvidence for many rows. Steps, each one
// statement for the whole slice:
//  1. the ADR-0137 D5 fence: the shared per-document lock of every key, then
//     the tombstones younger than the ingest origin (refused rows get
//     ErrSourceErased and are not written), then the version fence;
//  2. the rows, in slice order — a row whose triple an earlier row of the
//     slice holds is not sent; it answers that row's id, inserted=false, as
//     it would have after that row committed. ingested_at is clock_timestamp()
//     plus the row's position in microseconds, so the slice's rows are
//     strictly increasing in ingest order and LatestBySourceKey keeps meaning
//     "most recently ingested" even inside one statement;
//  3. the existing ids of rows the archive already held (the conflict arm);
//  4. one outbox item per NEW row, in slice order.
func insertEvidenceMany(ctx context.Context, tx pgx.Tx, evs []domain.Evidence) ([]domain.EvidenceInsertResult, error) {
	out := make([]domain.EvidenceInsertResult, len(evs))
	rows := make([]evidenceRow, len(evs))
	live := make([]int, 0, len(evs)) // indexes not refused
	for n, ev := range evs {
		if err := checkEvidence(ev); err != nil {
			out[n].Err = err
			continue
		}
		r, err := evidenceRowArgs(ev)
		if err != nil {
			out[n].Err = err
			continue
		}
		rows[n] = r
		live = append(live, n)
	}
	if len(live) == 0 {
		return out, nil
	}

	// 1. The fence. Shared locks never wait on each other, only on an erase's
	// exclusive one, so the order they are taken in is free; sorted anyway.
	keySet := map[string]bool{}
	for _, n := range live {
		keySet[rows[n].sourceKey] = true
	}
	keys := make([]string, 0, len(keySet))
	for k := range keySet {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext(k)) FROM unnest($1::text[]) AS k`, keys); err != nil {
		return nil, fmt.Errorf("evidence insert: erasure fence: lock: %w", err)
	}
	erased, err := erasedSourcesAfterOrigin(ctx, tx, keys)
	if err != nil {
		return nil, fmt.Errorf("evidence insert: %w", err)
	}
	refused := map[string]error{}
	for _, k := range keys {
		if erased[k] {
			refused[k] = fmt.Errorf("evidence insert: document %s: %w", k, domain.ErrSourceErased)
			continue
		}
		if err := sourceVersionFence(ctx, tx, k); err != nil {
			refused[k] = fmt.Errorf("evidence insert: %w", err)
		}
	}

	// 2. The rows.
	first := map[string]int{} // triple → the slice row that writes it
	var send []int
	for _, n := range live {
		if err := refused[rows[n].sourceKey]; err != nil {
			out[n].Err = err
			continue
		}
		tk := rows[n].tripleKey()
		if _, dup := first[tk]; dup {
			continue
		}
		first[tk] = n
		send = append(send, n)
	}
	inserted := map[string]bool{} // id key → written by this call
	for lo := 0; lo < len(send); lo += insertManyChunk {
		hi := min(lo+insertManyChunk, len(send))
		var sb strings.Builder
		sb.WriteString(`
		INSERT INTO evidence (id, namespace_id, source_id, source_key, source_revision_key, source_revision,
			source_time, ingested_at, content_hash_key, content_hash, content_bytes, classification,
			parties, cursor, trace_id, revises_id, derived_from, history_load)
		VALUES `)
		args := make([]any, 0, (hi-lo)*17)
		for k, n := range send[lo:hi] {
			if k > 0 {
				sb.WriteByte(',')
			}
			b := len(args)
			p := func(i int) string { return "$" + strconv.Itoa(b+i) }
			sb.WriteString("(" + p(1) + "::text::uuid," + p(2) + "," + p(3) + "," + p(4) + "," + p(5) + "," + p(6) + "," +
				p(7) + ",COALESCE(" + p(8) + "::timestamptz, clock_timestamp() + interval '" + strconv.Itoa(lo+k) + " microseconds')," +
				p(9) + "," + p(10) + "," + p(11) + "," + p(12) + "," + p(13) + "," + p(14) + "," + p(15) + "," +
				p(16) + "::text::uuid," + p(17) + "::text::uuid," + historyLoadLiteral(ctx) + ")")
			args = append(args, rows[n].args()...)
		}
		sb.WriteString(` ON CONFLICT ON CONSTRAINT evidence_source_revision_unique DO NOTHING RETURNING id::text`)
		rs, err := tx.Query(ctx, sb.String(), args...)
		if err != nil {
			return nil, err
		}
		for rs.Next() {
			var k string
			if err := rs.Scan(&k); err != nil {
				rs.Close()
				return nil, err
			}
			inserted[k] = true
		}
		rs.Close()
		if err := rs.Err(); err != nil {
			return nil, err
		}
	}

	// 3. The conflict arm: rows the archive already held answer its ids.
	var replays []int
	for _, n := range send {
		if inserted[rows[n].idKey] {
			out[n] = domain.EvidenceInsertResult{ID: domain.EvidenceIDFromKey(rows[n].idKey), Inserted: true}
		} else {
			replays = append(replays, n)
		}
	}
	if len(replays) > 0 {
		revs := make([]evidenceRow, len(replays))
		for k, n := range replays {
			revs[k] = rows[n]
		}
		ids, err := revisionIDs(ctx, tx, revs)
		if err != nil {
			return nil, fmt.Errorf("evidence replay lookup: %w", err)
		}
		for k, n := range replays {
			if ids[k] == "" {
				return nil, fmt.Errorf("evidence replay lookup: %w", pgx.ErrNoRows)
			}
			out[n] = domain.EvidenceInsertResult{ID: domain.EvidenceIDFromKey(ids[k])}
		}
	}
	// Rows a slice row before them wrote (or replayed) answer as replays of it.
	for _, n := range live {
		if out[n].Err != nil || out[n].ID != "" {
			continue
		}
		f := first[rows[n].tripleKey()]
		out[n] = domain.EvidenceInsertResult{ID: out[f].ID}
	}

	// 4. The outbox, in slice order (memo §11: evidence and outbox both or
	// neither, in this transaction).
	var obNS, obID []string
	for _, n := range send {
		if out[n].Inserted {
			obNS = append(obNS, rows[n].ns)
			obID = append(obID, rows[n].idKey)
		}
	}
	if len(obID) > 0 {
		if _, err := tx.Exec(ctx, `
			INSERT INTO evidence_outbox (namespace_id, evidence_id)
			SELECT u.ns, u.id::uuid FROM unnest($1::text[], $2::text[]) WITH ORDINALITY AS u(ns, id, ord)
			ORDER BY u.ord`, obNS, obID); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// erasedSourcesAfterOrigin is erasedAfterOrigin for many document ids (no
// digest): the ids whose tombstone is younger than ctx's ingest origin; empty
// without a query when ctx carries none.
func erasedSourcesAfterOrigin(ctx context.Context, q pgxQuerier, documentIDs []string) (map[string]bool, error) {
	out := map[string]bool{}
	origin, ok := domain.IngestOriginFrom(ctx)
	if !ok || len(documentIDs) == 0 {
		return out, nil
	}
	rs, err := q.Query(ctx, `SELECT DISTINCT document_id FROM memory_erasure_targets
		WHERE document_id = ANY($1) AND erased_at > $2`, documentIDs, origin)
	if err != nil {
		return nil, fmt.Errorf("erasure fence: tombstone: %w", err)
	}
	defer rs.Close()
	for rs.Next() {
		var id string
		if err := rs.Scan(&id); err != nil {
			return nil, fmt.Errorf("erasure fence: tombstone: %w", err)
		}
		out[id] = true
	}
	if err := rs.Err(); err != nil {
		return nil, fmt.Errorf("erasure fence: tombstone: %w", err)
	}
	return out, nil
}

// SourcesErased implements domain.EvidenceErasureFenceMany: SourceErased for
// many keys in one read. Advisory, like SourceErased.
func (s *PgEvidenceStore) SourcesErased(ctx context.Context, sourceKeys []string) (map[string]bool, error) {
	return erasedSourcesAfterOrigin(ctx, s.pool, sourceKeys)
}

var _ domain.EvidenceErasureFenceMany = (*PgEvidenceStore)(nil)

// revisionIDs answers, per row, the id of the archived row holding its replay
// key, or "" when none does — one statement.
func revisionIDs(ctx context.Context, q pgxQuerier, rows []evidenceRow) ([]string, error) {
	out := make([]string, len(rows))
	if len(rows) == 0 {
		return out, nil
	}
	ns := make([]string, len(rows))
	src := make([]string, len(rows))
	key := make([]string, len(rows))
	rk := make([][]byte, len(rows))
	rt := make([]string, len(rows))
	for i, r := range rows {
		ns[i], src[i], key[i], rk[i], rt[i] = r.ns, r.sourceID, r.sourceKey, r.revKey, r.revText
	}
	rs, err := q.Query(ctx, `
		SELECT u.ord, e.id::text
		FROM unnest($1::text[], $2::text[], $3::text[], $4::bytea[], $5::text[]) WITH ORDINALITY AS u(ns, src, key, rk, rt, ord)
		JOIN evidence e ON e.namespace_id = u.ns AND e.source_id = u.src AND e.source_key = u.key
		 AND e.source_revision_key = u.rk AND e.source_revision = u.rt`, ns, src, key, rk, rt)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	for rs.Next() {
		var ord int64
		var id string
		if err := rs.Scan(&ord, &id); err != nil {
			return nil, err
		}
		out[ord-1] = id
	}
	return out, rs.Err()
}

// Revisions implements domain.EvidenceTx: per revision, the id of the row
// holding it ("" = the archive does not hold it), seeing this transaction's
// rows.
func (t *pgEvidenceTx) Revisions(ctx context.Context, revs []domain.EvidenceSourceRevision) ([]domain.EvidenceID, error) {
	rows := make([]evidenceRow, len(revs))
	for i, v := range revs {
		rows[i] = evidenceRow{ns: orDefaultNamespace(v.NamespaceID), sourceID: v.SourceID, sourceKey: v.SourceKey}
		rows[i].revKey, rows[i].revText = domain.SplitEvidenceDigest(v.SourceRevision)
	}
	ids, err := revisionIDs(ctx, t.tx, rows)
	if err != nil {
		return nil, fmt.Errorf("evidence revisions: %w", err)
	}
	out := make([]domain.EvidenceID, len(ids))
	for i, id := range ids {
		out[i] = domain.EvidenceIDFromKey(id)
	}
	return out, nil
}

// LatestBySourceKeys implements domain.EvidenceTx: LatestBySourceKey for many
// keys in one statement (nil where the source never sent the key), seeing this
// transaction's rows.
func (t *pgEvidenceTx) LatestBySourceKeys(ctx context.Context, keys []domain.EvidenceSourceKey) ([]*domain.Evidence, error) {
	out := make([]*domain.Evidence, len(keys))
	if len(keys) == 0 {
		return out, nil
	}
	ns := make([]string, len(keys))
	src := make([]string, len(keys))
	key := make([]string, len(keys))
	for i, k := range keys {
		ns[i], src[i], key[i] = orDefaultNamespace(k.NamespaceID), k.SourceID, k.SourceKey
	}
	rs, err := t.tx.Query(ctx, `
		SELECT u.ord, e.id::text, e.namespace_id, e.source_id, e.source_key, e.rev,
			e.source_time, e.ingested_at, e.hash, e.content_bytes, e.classification,
			e.parties, e.cursor, e.trace_id, e.revises, e.derived
		FROM unnest($1::text[], $2::text[], $3::text[]) WITH ORDINALITY AS u(ns, src, key, ord)
		CROSS JOIN LATERAL (
			SELECT id, namespace_id, source_id, source_key, `+objects.EvidenceDigestSQL("", "source_revision")+` AS rev,
				source_time, ingested_at, `+objects.EvidenceDigestSQL("", "content_hash")+` AS hash, content_bytes,
				classification, parties, cursor, trace_id,
				COALESCE(revises_id::text, '') AS revises, COALESCE(derived_from::text, '') AS derived
			FROM evidence
			WHERE namespace_id = u.ns AND source_id = u.src AND source_key = u.key
			ORDER BY ingested_at DESC, id DESC LIMIT 1) e`, ns, src, key)
	if err != nil {
		return nil, fmt.Errorf("evidence latest by source keys: %w", err)
	}
	defer rs.Close()
	for rs.Next() {
		var (
			ord              int64
			ev               domain.Evidence
			id               string
			srcTime          *time.Time
			revises, derived string
		)
		if err := rs.Scan(&ord, &id, &ev.NamespaceID, &ev.SourceID, &ev.SourceKey, &ev.SourceRevision,
			&srcTime, &ev.IngestedAt, (*string)(&ev.ContentHash), &ev.ContentBytes, &ev.Classification,
			&ev.Parties, &ev.Cursor, &ev.TraceID, &revises, &derived); err != nil {
			return nil, fmt.Errorf("evidence latest by source keys: %w", err)
		}
		ev.ID = domain.EvidenceIDFromKey(id)
		if srcTime != nil {
			ev.SourceTime = *srcTime
		}
		ev.RevisesID = domain.EvidenceIDFromKey(revises)
		ev.DerivedFrom = domain.EvidenceIDFromKey(derived)
		out[ord-1] = &ev
	}
	if err := rs.Err(); err != nil {
		return nil, fmt.Errorf("evidence latest by source keys: %w", err)
	}
	return out, nil
}
