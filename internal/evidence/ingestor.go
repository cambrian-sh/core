// Package evidence implements the write path of the knowledge substrate's
// evidence foundation (ADR-0105): preserve what arrived, immutably, before any
// semantic processing touches it.
//
// The package owns exactly one hard thing — the content-first commit ordering
// (memo §10) — and encodes it in control flow rather than convention:
//
//  1. bytes  → ContentStore.Put   (idempotent under the content hash)
//  2. verify → ContentStore.Has   (the pointer must resolve BEFORE it is published)
//  3. commit → EvidenceStore.Insert (evidence + outbox, atomically)
//  4. ONLY THEN may the caller acknowledge the sender
//  5. orphan blobs from crashes between 1 and 3 are garbage, not damage —
//     ContentStore.GC collects them
//
// The inverted order (rows before bytes) was a reviewed-and-caught bug: a crash
// between the two leaves an evidence row whose source material cannot be
// reprocessed — a silent, permanent hole in the archive.
package evidence

import (
	"context"
	"errors"
	"fmt"
	"unicode/utf8"

	"github.com/cambrian-sh/core/domain"
)

// Raw is the delivery shape this package archives. It lives in domain
// (domain.RawEvidence) so plugins can hand deliveries to the kernel seam
// without importing internals; the alias keeps this package's vocabulary.
type Raw = domain.RawEvidence

// Ingestor turns raw deliveries into durable evidence under the ordering
// contract above.
type Ingestor struct {
	blobs domain.ContentStore
	store domain.EvidenceStore
	// fence is the store's early erasure answer when it offers one (ADR-0137 D5):
	// checked before the bytes are put, so a refused replay does not write erased
	// content back into the content store. nil for a store without one; the
	// authoritative fence is inside the store's Insert either way.
	fence domain.EvidenceErasureFence
}

// NewIngestor builds an evidence ingestor. Both stores are required at
// construction (post-construction safety: a nil store must be a wiring error
// at boot, not a nil-pointer surprise on the first delivery).
func NewIngestor(blobs domain.ContentStore, store domain.EvidenceStore) (*Ingestor, error) {
	if blobs == nil || store == nil {
		return nil, fmt.Errorf("evidence ingestor: both a content store and an evidence store are required")
	}
	fence, _ := store.(domain.EvidenceErasureFence)
	return &Ingestor{blobs: blobs, store: store, fence: fence}, nil
}

// contentNodeType labels evidence blobs in the ContentStore so GC policies and
// operators can tell an archive blob from workspace offload.
const contentNodeType = "evidence"

// snippetLimit bounds the inline resilience snippet stored beside the blob.
const snippetLimit = 256

// Ingest preserves one delivery and returns the evidence identity.
//
// inserted=false means the delivery was a replay of an already-archived
// (source, key, revision) triple: nothing was written anywhere, and the
// returned id is the existing row's. Either way, when Ingest returns nil the
// caller may acknowledge the sender — and MUST NOT before (ADR-0105 D2 step 4).
func (i *Ingestor) Ingest(ctx context.Context, raw Raw) (id domain.EvidenceID, inserted bool, err error) {
	return i.ingest(ctx, raw, i.store.Get, i.store.Insert)
}

// ingest is Ingest over a row reader and writer: the store's own (one
// transaction per delivery) or a batch transaction's (IngestBatch). Every step
// before the row is the same either way, so the batch cannot drift from the
// per-delivery contract.
func (i *Ingestor) ingest(ctx context.Context, raw Raw,
	get func(ctx context.Context, id domain.EvidenceID) (*domain.Evidence, error),
	insert func(ctx context.Context, ev domain.Evidence) (domain.EvidenceID, bool, error),
) (id domain.EvidenceID, inserted bool, err error) {
	// 0. ADR-0137 D5 (ENG-1866): a delivery whose source was erased after its
	// ingest origin (a reactive journal replay, a retried delivery) is refused
	// before anything is written — its bytes included, which an erase already
	// deleted from the content store. Insert re-checks under the erase lock.
	// 0b. ENG-1611: material a pipeline node fetched carries exactly its
	// parent's classification and parties (memo §12: derived records inherit
	// monotonically, never widen). Resolved before any byte is written.
	// 1. Bytes first. Put is idempotent under the CID, so a crash-and-retry
	// re-puts the same content harmlessly.
	// 2. Verify the pointer resolves before anything references it. Publishing
	// evidence whose content is not retrievable is the exact failure the
	// ordering exists to prevent, so a false here is an error, not a warning.
	// (All in prepare, shared with IngestMany.)
	ev, err := i.prepare(ctx, raw, nil, get)
	if err != nil {
		return "", false, err
	}

	// 3. Atomically publish evidence + outbox, idempotent by source revision key.
	id, inserted, err = insert(ctx, ev)
	if err != nil {
		// The blob may now be an orphan. That is the deliberate trade (harmless
		// garbage over a dangling reference); GC owns the cleanup.
		return "", false, fmt.Errorf("evidence ingest: commit: %w", err)
	}
	return id, inserted, nil
}

// evidenceRow is the evidence row a verified delivery becomes.
func evidenceRow(raw Raw, cid domain.CID) domain.Evidence {
	return domain.Evidence{
		ID:             raw.ID,
		NamespaceID:    raw.NamespaceID,
		SourceID:       raw.SourceID,
		SourceKey:      raw.SourceKey,
		SourceRevision: raw.SourceRevision,
		SourceTime:     raw.SourceTime,
		ContentHash:    cid,
		ContentBytes:   int64(len(raw.Bytes)),
		Classification: raw.Classification,
		// Parties travels with Classification and for the same reason: both are
		// derived at the ingress, and both are meaningless if they do not reach
		// the row the policy filters. Omitting it here dropped every derived
		// party silently — the rules resolved, the delivery carried them, the
		// column existed and the INSERT bound it, and `evidence.parties` was
		// empty on every row in the deployment (ADR-0121).
		Parties:     raw.Parties,
		Cursor:      raw.Cursor,
		TraceID:     raw.TraceID,
		RevisesID:   raw.RevisesID,
		DerivedFrom: raw.DerivedFrom,
	}
}

// prepare is ingest's every step before the row (validation, the early
// erasure answer unless erased is already known, derived inheritance, bytes
// put and verified): the row to write, or the refusal.
func (i *Ingestor) prepare(ctx context.Context, raw Raw, erased *bool,
	get func(ctx context.Context, id domain.EvidenceID) (*domain.Evidence, error),
) (domain.Evidence, error) {
	raw, err := i.check(ctx, raw, erased, get)
	if err != nil {
		return domain.Evidence{}, err
	}
	cid, err := i.blobs.Put(ctx, raw.Bytes, contentNodeType, nil, snippet(raw.Bytes))
	if err != nil {
		return domain.Evidence{}, fmt.Errorf("evidence ingest: store bytes: %w", err)
	}
	return i.verified(ctx, raw, cid)
}

// check is prepare's steps before the bytes: validation, the early erasure
// answer (unless erased is already known), derived inheritance. It returns
// the delivery with its inherited labels.
func (i *Ingestor) check(ctx context.Context, raw Raw, erased *bool,
	get func(ctx context.Context, id domain.EvidenceID) (*domain.Evidence, error),
) (Raw, error) {
	if len(raw.Bytes) == 0 {
		return raw, fmt.Errorf("evidence ingest: delivery carries no bytes")
	}
	if raw.SourceID == "" || raw.SourceKey == "" {
		return raw, fmt.Errorf("evidence ingest: source_id and source_key are required")
	}
	if erased == nil && i.fence != nil {
		e, err := i.fence.SourceErased(ctx, raw.SourceKey)
		if err != nil {
			return raw, fmt.Errorf("evidence ingest: erasure fence: %w", err)
		}
		erased = &e
	}
	if erased != nil && *erased {
		return raw, fmt.Errorf("evidence ingest: source %s: %w", raw.SourceKey, domain.ErrSourceErased)
	}
	if raw.DerivedFrom != "" {
		if err := inheritFromParent(ctx, get, &raw); err != nil {
			return raw, err
		}
	}
	return raw, nil
}

// verified is prepare's last step: the pointer must resolve before anything
// references it; then the row.
func (i *Ingestor) verified(ctx context.Context, raw Raw, cid domain.CID) (domain.Evidence, error) {
	ok, err := i.blobs.Has(ctx, cid)
	if err != nil {
		return domain.Evidence{}, fmt.Errorf("evidence ingest: verify content %s: %w", cid, err)
	}
	if !ok {
		return domain.Evidence{}, fmt.Errorf("evidence ingest: content %s not retrievable after put", cid)
	}
	return evidenceRow(raw, cid), nil
}

// inheritFromParent gives a derived delivery its parent's classification and
// parties (ENG-1611). The parent must exist in the same namespace; the delivery
// may carry no labels of its own or exactly the parent's. Anything else is
// refused: a union could widen what a tag predicate admits, and a narrower set
// would widen it outright.
func inheritFromParent(ctx context.Context, get func(ctx context.Context, id domain.EvidenceID) (*domain.Evidence, error), raw *Raw) error {
	parent, err := get(ctx, raw.DerivedFrom)
	if err != nil || parent == nil {
		return fmt.Errorf("evidence ingest: %w: parent %s is not readable (%v); nothing derived from it is archived",
			domain.ErrDerivedEvidence, raw.DerivedFrom, err)
	}
	if orNS(parent.NamespaceID) != orNS(raw.NamespaceID) {
		return fmt.Errorf("evidence ingest: %w: parent %s is in namespace %q, the delivery in %q",
			domain.ErrDerivedEvidence, raw.DerivedFrom, parent.NamespaceID, raw.NamespaceID)
	}
	if len(raw.Classification) > 0 && !sameSet(raw.Classification, parent.Classification) {
		return fmt.Errorf("evidence ingest: %w: classification %v differs from the parent's %v",
			domain.ErrDerivedEvidence, raw.Classification, parent.Classification)
	}
	if len(raw.Parties) > 0 && !sameSet(raw.Parties, parent.Parties) {
		return fmt.Errorf("evidence ingest: %w: parties differ from the parent's", domain.ErrDerivedEvidence)
	}
	raw.Classification = append([]string(nil), parent.Classification...)
	raw.Parties = append([]string(nil), parent.Parties...)
	return nil
}

// ErrBatchUnsupported is IngestBatch's answer when the evidence store cannot
// open a batch transaction (it does not implement domain.EvidenceTransactor).
// A caller falls back to per-delivery Ingest.
var ErrBatchUnsupported = errors.New("evidence ingest: the evidence store cannot batch")

// CanBatch reports whether IngestBatch can run over this ingestor's store.
func (i *Ingestor) CanBatch() bool {
	_, ok := i.store.(domain.EvidenceTransactor)
	return ok
}

// IngestBatch preserves many deliveries under ONE evidence transaction
// (ADR-0162 D1 "raw preservation batched below the EvidencePreserver port",
// ADR-0173 D2, ENG-2414). fn receives the batch: each b.Ingest runs Ingest's
// exact steps — validation, the early erasure answer, derived-material
// inheritance, bytes put and verified in the content store, then the row —
// with the evidence row and its outbox item written in the batch's
// transaction, so content-first ordering holds per delivery and every row
// commits at once. Dedup on the source triple, revision lookups
// (LatestBySourceKey) and the store's authoritative erasure fence see the
// batch's own earlier rows. b.Exec / b.Query run the caller's own statements
// in the same transaction.
//
// A refusal of one delivery (an erased source, a missing key, empty bytes, a
// derived delivery whose labels are not its parent's) is that b.Ingest's
// error; the transaction stays usable and the caller decides what to do with
// the delivery. fn's error rolls the whole batch back, nil commits it; the
// caller may acknowledge any delivery of the batch only after IngestBatch
// returned nil (ADR-0105 D2 step 4). Orphan blobs of a rolled-back batch are
// GC's, as for Ingest.
func (i *Ingestor) IngestBatch(ctx context.Context, fn func(ctx context.Context, b domain.EvidenceBatch) error) error {
	tr, ok := i.store.(domain.EvidenceTransactor)
	if !ok {
		return ErrBatchUnsupported
	}
	if fn == nil {
		return fmt.Errorf("evidence ingest batch: no work given")
	}
	return tr.InEvidenceTx(ctx, func(ctx context.Context, tx domain.EvidenceTx) error {
		return fn(ctx, &batch{i: i, tx: tx})
	})
}

// batch is the domain.EvidenceBatch of one IngestBatch call.
type batch struct {
	i  *Ingestor
	tx domain.EvidenceTx
}

func (b *batch) Ingest(ctx context.Context, raw Raw) (domain.EvidenceID, bool, error) {
	return b.i.ingest(ctx, raw, b.tx.Get, b.tx.Insert)
}

// IngestMany implements domain.EvidenceBatch: every record's steps before the
// row (Ingest's, in page order — so each record's bytes are durable and
// verified before any row of the page is written, ADR-0105 D2), then one
// set-wise InsertMany for the records not refused. The early erasure answer is
// read for the page's keys in one statement when the fence can.
func (b *batch) IngestMany(ctx context.Context, raws []Raw) ([]domain.EvidenceInsertResult, error) {
	out := make([]domain.EvidenceInsertResult, len(raws))
	var erased map[string]bool
	if many, ok := b.i.fence.(domain.EvidenceErasureFenceMany); ok {
		keys := make([]string, 0, len(raws))
		for _, r := range raws {
			if r.SourceKey != "" {
				keys = append(keys, r.SourceKey)
			}
		}
		var err error
		if erased, err = many.SourcesErased(ctx, keys); err != nil {
			return nil, fmt.Errorf("evidence ingest: erasure fence: %w", err)
		}
	}
	checked := make([]Raw, 0, len(raws))
	at := make([]int, 0, len(raws))
	for n, raw := range raws {
		var known *bool
		if erased != nil {
			e := erased[raw.SourceKey]
			known = &e
		}
		c, err := b.i.check(ctx, raw, known, b.tx.Get)
		if err != nil {
			out[n].Err = err
			continue
		}
		checked = append(checked, c)
		at = append(at, n)
	}
	// Bytes first: the page's bodies in one PutMany when the content store
	// batches (one read transaction when every body is already durable — the
	// fill staged them, ENG-2480 — instead of a read transaction and a log line
	// per record; T-20261121-a-history-fill-s-first-rows-wait-on-per-record),
	// else Put per record. Put's semantics per item either way; each pointer is
	// then verified before any row is written.
	cids := make([]domain.CID, len(checked))
	var putErr []error
	if bp, ok := b.i.blobs.(domain.ContentBatchPutter); ok && len(checked) > 0 {
		items := make([]domain.ContentPut, len(checked))
		for k, c := range checked {
			items[k] = domain.ContentPut{Data: c.Bytes, NodeType: contentNodeType, Snippet: snippet(c.Bytes)}
		}
		got, err := bp.PutMany(ctx, items)
		if err != nil {
			putErr = make([]error, len(checked))
			for k := range putErr {
				putErr[k] = fmt.Errorf("evidence ingest: store bytes: %w", err)
			}
		} else {
			cids = got
		}
	} else {
		putErr = make([]error, len(checked))
		for k, c := range checked {
			cid, err := b.i.blobs.Put(ctx, c.Bytes, contentNodeType, nil, snippet(c.Bytes))
			if err != nil {
				putErr[k] = fmt.Errorf("evidence ingest: store bytes: %w", err)
			}
			cids[k] = cid
		}
	}
	rows := make([]domain.Evidence, 0, len(checked))
	keep := at[:0:0]
	for k, c := range checked {
		if putErr != nil && putErr[k] != nil {
			out[at[k]].Err = putErr[k]
			continue
		}
		ev, err := b.i.verified(ctx, c, cids[k])
		if err != nil {
			out[at[k]].Err = err
			continue
		}
		rows = append(rows, ev)
		keep = append(keep, at[k])
	}
	at = keep
	if len(rows) == 0 {
		return out, nil
	}
	res, err := b.tx.InsertMany(ctx, rows)
	if err != nil {
		return nil, fmt.Errorf("evidence ingest: commit: %w", err)
	}
	for k, r := range res {
		if r.Err != nil {
			r.Err = fmt.Errorf("evidence ingest: commit: %w", r.Err)
		}
		out[at[k]] = r
	}
	return out, nil
}

func (b *batch) LatestBySourceKey(ctx context.Context, namespace, sourceID, sourceKey string) (*domain.Evidence, error) {
	return b.tx.LatestBySourceKey(ctx, namespace, sourceID, sourceKey)
}

func (b *batch) LatestBySourceKeys(ctx context.Context, keys []domain.EvidenceSourceKey) ([]*domain.Evidence, error) {
	return b.tx.LatestBySourceKeys(ctx, keys)
}

func (b *batch) Revisions(ctx context.Context, revs []domain.EvidenceSourceRevision) ([]domain.EvidenceID, error) {
	return b.tx.Revisions(ctx, revs)
}

func (b *batch) Exec(ctx context.Context, sql string, args ...any) (int64, error) {
	return b.tx.Exec(ctx, sql, args...)
}

func (b *batch) Query(ctx context.Context, sql string, args []any, row func(scan func(dest ...any) error) error) error {
	return b.tx.Query(ctx, sql, args, row)
}

// orNS treats an empty namespace as the default one, as the stores do.
func orNS(ns string) string {
	if ns == "" {
		return "default"
	}
	return ns
}

// sameSet reports whether a and b hold the same strings (order and duplicates
// ignored).
func sameSet(a, b []string) bool {
	in := func(xs []string) map[string]bool {
		m := make(map[string]bool, len(xs))
		for _, x := range xs {
			m[x] = true
		}
		return m
	}
	ma, mb := in(a), in(b)
	if len(ma) != len(mb) {
		return false
	}
	for k := range ma {
		if !mb[k] {
			return false
		}
	}
	return true
}

// Stage makes one delivery's bytes durable in the content store WITHOUT
// writing an evidence row — step 1 of the ordering contract, alone.
//
// Exists for the raw-delivery lane (ADR-0112 §6): a transport stages the
// original bytes, sends only the CID through the signal journal (bodies never
// ride the journal, ADR-0104), and the ingest_raw action later re-presents the
// bytes to Ingest — whose own Put is idempotent under the same CID. A crash
// between Stage and Ingest leaves an orphan blob: garbage, not damage, GC's
// problem. Defined HERE so the content-node shape (type, snippet) can never
// drift from what Ingest writes.
func (i *Ingestor) Stage(ctx context.Context, data []byte) (domain.CID, error) {
	if len(data) == 0 {
		return "", fmt.Errorf("evidence stage: delivery carries no bytes")
	}
	cid, err := i.blobs.Put(ctx, data, contentNodeType, nil, snippet(data))
	if err != nil {
		return "", fmt.Errorf("evidence stage: store bytes: %w", err)
	}
	ok, err := i.blobs.Has(ctx, cid)
	if err != nil {
		return "", fmt.Errorf("evidence stage: verify content %s: %w", cid, err)
	}
	if !ok {
		return "", fmt.Errorf("evidence stage: content %s not retrievable after put", cid)
	}
	return cid, nil
}

// StageMany is Stage for a page of deliveries: every body made durable in the
// content store before any of them is journaled, with ONE content-store commit
// for the page when the store can batch (domain.ContentBatchPutter, ENG-2480) —
// a history fill otherwise paid one fsync'd commit per record. cids[i] is
// bodies[i]'s CID, exactly what Stage would return for it (same node type, same
// snippet, same dedup). All or nothing: on error the caller journals nothing of
// the page, which is the ADR-0112 §6 ordering (bytes before the signal) at page
// granularity. Bodies a failed batch leaves behind are orphans, GC's problem,
// as for Stage. A store without the capability is staged body by body.
func (i *Ingestor) StageMany(ctx context.Context, bodies [][]byte) ([]domain.CID, error) {
	for n, data := range bodies {
		if len(data) == 0 {
			return nil, fmt.Errorf("evidence stage: delivery %d of the page carries no bytes", n)
		}
	}
	bp, ok := i.blobs.(domain.ContentBatchPutter)
	if !ok {
		cids := make([]domain.CID, len(bodies))
		for n, data := range bodies {
			cid, err := i.Stage(ctx, data)
			if err != nil {
				return nil, err
			}
			cids[n] = cid
		}
		return cids, nil
	}
	items := make([]domain.ContentPut, len(bodies))
	for n, data := range bodies {
		items[n] = domain.ContentPut{Data: data, NodeType: contentNodeType, Snippet: snippet(data)}
	}
	cids, err := bp.PutMany(ctx, items)
	if err != nil {
		return nil, fmt.Errorf("evidence stage: store a page of %d bodies: %w", len(bodies), err)
	}
	if len(cids) != len(bodies) {
		return nil, fmt.Errorf("evidence stage: the content store answered %d CIDs for %d bodies", len(cids), len(bodies))
	}
	// Step 2 of the ordering contract, per body: the pointer must resolve before
	// a signal carries it. Read transactions only — no commit, no fsync.
	for _, cid := range cids {
		ok, err := i.blobs.Has(ctx, cid)
		if err != nil {
			return nil, fmt.Errorf("evidence stage: verify content %s: %w", cid, err)
		}
		if !ok {
			return nil, fmt.Errorf("evidence stage: content %s not retrievable after put", cid)
		}
	}
	return cids, nil
}

// FetchStaged resolves staged bytes by CID — the read half the ingest_raw
// action needs to turn a journaled reference back into the original delivery.
func (i *Ingestor) FetchStaged(ctx context.Context, cid domain.CID) ([]byte, error) {
	node, err := i.blobs.Get(ctx, cid)
	if err != nil {
		return nil, fmt.Errorf("evidence fetch: content %s: %w", cid, err)
	}
	return node.Data, nil
}

// snippet returns a bounded, valid-UTF-8 prefix for the blob's inline snippet,
// or "" for binary content — mirroring the ContentStore's own convention.
func snippet(b []byte) string {
	if !utf8.Valid(b) {
		return ""
	}
	if len(b) <= snippetLimit {
		return string(b)
	}
	cut := b[:snippetLimit]
	for len(cut) > 0 && !utf8.Valid(cut) {
		cut = cut[:len(cut)-1]
	}
	return string(cut)
}
