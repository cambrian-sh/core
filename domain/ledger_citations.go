package domain

import (
	"context"
	"sort"
	"sync"
	"time"
)

// As-of citations on the run ledger (ADR-0161 D10, review F15). Every read of
// the object tables that a ledger entry was built from is recorded on the
// entry with the time and history view it read under and the ingress mapping
// revisions its inputs were written by, so a later audit can re-read exactly
// those inputs (as_of(observed, At)) and a mapping repair can mark the entry
// "inputs repaired". Invalidation of datasets and models built on such entries
// is ADR-0165; decision records are ADR-0169.
//
// How a citation reaches an entry: the object read seam (authz.ScopedObjects —
// every principal-serving read of the object tables) cites each answer into
// the ReadCitations collector on the caller's context, when there is one. The
// ToolExecutor opens a collector around every dispatched tool call and hands
// what was cited to the ledger writer with the call's result; any other
// producer (a pipeline step recording a decision, a dataset build) opens its
// own collector with WithReadCitations around its reads and passes
// Citations() on its LedgerRecord. Nothing an agent writes becomes a citation.
//
// How an entry is marked: a mapping repair retires the rows the repaired
// revisions wrote as superseded (ADR-0147 D6); the event store marks, in the
// same transaction, every entry citing a (source, mapping revision) whose rows
// it retired (LedgerEntry.InputsRepaired). A source-side deletion is not a
// repair and marks nothing.

// The reads a citation names (LedgerReadCitation.Read).
const (
	CitedReadGetObject   = "get_object"
	CitedReadListObjects = "list_objects"
	CitedReadSeries      = "read_series"
	CitedReadBatch       = "batch_as_of"
)

// LedgerCitedRevision is one ingress mapping revision a read's inputs were
// written by: Source is the evidence source ("ingress:<id>"), Revision the
// mapping revision (typed-row clocks, ADR-0161 D5).
type LedgerCitedRevision struct {
	Source   string `json:"source"`
	Revision int    `json:"revision"`
}

// LedgerReadCitation is one read a ledger entry was built from (ADR-0161 D10).
type LedgerReadCitation struct {
	// Read names the read (CitedRead*).
	Read      string `json:"read"`
	Namespace string `json:"namespace"`
	// At and View are the as-of time and history view the read was answered
	// in. A current read (no as_of) is cited as View observed at the time it
	// ran: the object tables hold exactly what was applied and not retired
	// then, so as_of(observed, At) reproduces it.
	At   time.Time `json:"as_of"`
	View string    `json:"view"`
	// Bound is the as-of answer's bound (ObjectBound*); "" for a current read.
	Bound string `json:"bound,omitempty"`
	// EntityIDs are the objects the answer covered (a point read's entity, a
	// list page's rows, a batch's pairs), at most CitationMaxEntities; a
	// grouped list cites none (its buckets name no object).
	EntityIDs []string `json:"entity_ids,omitempty"`
	// MappingRevisions are the mapping revisions the read's inputs were
	// written by: those the answer stated (an as-of answer's winning rows)
	// plus, resolved by the ledger store when the entry is stored, those of
	// the cited objects' rows that existed when the read ran. Sorted.
	MappingRevisions []LedgerCitedRevision `json:"mapping_revisions,omitempty"`
	// RequireTags are the scope tags a batched read was limited to
	// (ObjectsBatchRequest.RequireTags), sorted; empty for an unlimited read.
	RequireTags []string `json:"require_tags,omitempty"`
}

// CitationMaxEntities bounds the entity ids one citation keeps (a list page is
// at most a few hundred rows; a batch may be far larger). A citation over the
// bound keeps the first ones and its stated revisions.
const CitationMaxEntities = 2000

// InputsRepairedParticipant marks a plugin's own records that cite object
// reads (premium's method citations, ADR-0164 D5) when a mapping repair
// replaces the rows they were built from: the same "inputs repaired" mark the
// event store puts on run-ledger entries (ADR-0161 D10), handed to plugins
// whose records live outside the ledger. Add-many (app.Registry.
// AddInputsRepairedParticipant).
//
// It runs INSIDE the retirement transaction, after the ledger entries are
// marked, so no repair path can retire rows without marking; returning an
// error rolls the retirement back. repaired lists every (source, mapping
// revision) the retired rows were written by (non-empty, sorted); by is the
// retirement's retired_by ("mapping_revision:<n>"). A participant marks only
// records citing one of those pairs and keeps a record's first mark.
type InputsRepairedParticipant interface {
	// Name identifies the participant in errors and logs.
	Name() string
	// MarkInputsRepaired marks the participant's records through tx and
	// returns how many it newly marked.
	MarkInputsRepaired(ctx context.Context, tx ErasureTx, namespace string, repaired []LedgerCitedRevision, by string) (int64, error)
}

// LedgerInputsRepaired marks an entry whose cited inputs were written by a
// mapping revision that a repair has since replaced (ADR-0161 D10). By names
// the repair (the retirement's retired_by, "mapping_revision:<n>").
type LedgerInputsRepaired struct {
	At time.Time `json:"at"`
	By string    `json:"by"`
}

// ReadCitations collects the citations of the reads made under one context.
// Safe for concurrent use (a tool may read in parallel).
type ReadCitations struct {
	mu    sync.Mutex
	cites []LedgerReadCitation
}

type readCitationsKey struct{}

// WithReadCitations opens a collector on ctx: every object read made under the
// returned context cites itself into it (CiteRead). A collector already on ctx
// is replaced for the reads below, so a nested producer sees only its own.
func WithReadCitations(ctx context.Context) (context.Context, *ReadCitations) {
	c := &ReadCitations{}
	return context.WithValue(ctx, readCitationsKey{}, c), c
}

// CiteRead records c on the collector ctx carries; a no-op without one.
func CiteRead(ctx context.Context, c LedgerReadCitation) {
	rc, ok := ctx.Value(readCitationsKey{}).(*ReadCitations)
	if !ok || rc == nil {
		return
	}
	rc.mu.Lock()
	rc.cites = append(rc.cites, c)
	rc.mu.Unlock()
}

// Citations returns what was cited, in order; nil when nothing was (or rc is nil).
func (rc *ReadCitations) Citations() []LedgerReadCitation {
	if rc == nil {
		return nil
	}
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if len(rc.cites) == 0 {
		return nil
	}
	return append([]LedgerReadCitation(nil), rc.cites...)
}

// citation builds a citation of one read: the as-of answer's time, view and
// bound, or (current read) view observed at readAt.
func citation(read, namespace string, asOf *ObjectAsOfAnswer, readAt time.Time) LedgerReadCitation {
	c := LedgerReadCitation{Read: read, Namespace: namespace, At: readAt.UTC(), View: ObjectViewObserved}
	if asOf != nil {
		c.At, c.View, c.Bound = asOf.At.UTC(), asOf.View, asOf.Bound
	}
	return c
}

// ObjectViewCitation cites a GetObject / GetObjectAsOf answer.
func ObjectViewCitation(namespace string, v ObjectView, readAt time.Time) LedgerReadCitation {
	if v.Namespace != "" {
		namespace = v.Namespace
	}
	c := citation(CitedReadGetObject, namespace, v.AsOf, readAt)
	c.EntityIDs = []string{v.EntityID}
	revs := map[LedgerCitedRevision]struct{}{}
	for _, p := range v.Properties {
		addCitedRevision(revs, p.Source, p.MappingRevision)
	}
	for _, p := range v.Extras {
		addCitedRevision(revs, p.Source, p.MappingRevision)
	}
	c.MappingRevisions = sortedRevisions(revs)
	return c
}

// ObjectsResultCitation cites a ListObjects answer (its page's rows).
func ObjectsResultCitation(q ObjectsQuery, res ObjectsResult, readAt time.Time) LedgerReadCitation {
	c := citation(CitedReadListObjects, q.Namespace, res.AsOf, readAt)
	for _, r := range res.Rows {
		if len(c.EntityIDs) == CitationMaxEntities {
			break
		}
		c.EntityIDs = append(c.EntityIDs, r.EntityID)
	}
	return c
}

// SeriesCitation cites a ReadSeries answer.
func SeriesCitation(req ObjectSeriesRequest, res ObjectSeriesResult, readAt time.Time) LedgerReadCitation {
	c := citation(CitedReadSeries, req.Namespace, res.AsOf, readAt)
	c.EntityIDs = []string{req.EntityID}
	return c
}

// BatchCitation cites one page of a BatchAsOf answer. Each pair has its own T;
// the citation's At is the latest of them (an observed re-read at At sees
// every input any pair saw) and EntityIDs the pairs found.
func BatchCitation(req ObjectsBatchRequest, res ObjectsBatchResult, readAt time.Time) LedgerReadCitation {
	view := res.View
	if view == "" {
		view = req.View
	}
	c := LedgerReadCitation{Read: CitedReadBatch, Namespace: req.Namespace, View: view, Bound: ObjectBoundEntities}
	revs := map[LedgerCitedRevision]struct{}{}
	for _, it := range res.Items {
		if it.At.After(c.At) {
			c.At = it.At.UTC()
		}
		if !it.Found {
			continue
		}
		if len(c.EntityIDs) < CitationMaxEntities {
			c.EntityIDs = append(c.EntityIDs, it.EntityID)
		}
		for _, p := range it.Properties {
			addCitedRevision(revs, p.Source, p.MappingRevision)
		}
	}
	if c.At.IsZero() {
		c.At = readAt.UTC()
	}
	c.MappingRevisions = sortedRevisions(revs)
	if len(req.RequireTags) > 0 {
		c.RequireTags = append([]string(nil), req.RequireTags...)
		sort.Strings(c.RequireTags)
	}
	return c
}

func addCitedRevision(set map[LedgerCitedRevision]struct{}, source string, rev int) {
	if rev > 0 {
		set[LedgerCitedRevision{Source: source, Revision: rev}] = struct{}{}
	}
}

func sortedRevisions(set map[LedgerCitedRevision]struct{}) []LedgerCitedRevision {
	if len(set) == 0 {
		return nil
	}
	out := make([]LedgerCitedRevision, 0, len(set))
	for r := range set {
		out = append(out, r)
	}
	SortCitedRevisions(out)
	return out
}

// SortCitedRevisions orders revisions by source, then revision.
func SortCitedRevisions(rs []LedgerCitedRevision) {
	sort.Slice(rs, func(i, j int) bool {
		if rs[i].Source != rs[j].Source {
			return rs[i].Source < rs[j].Source
		}
		return rs[i].Revision < rs[j].Revision
	})
}

// LedgerCitationObserver hears every run-ledger entry recorded with read
// citations (ADR-0165 D5): the premium exposure ledger matches an agent's
// object reads against held-back evaluation populations and records the
// overlapping ones as exposure. Declared in domain so a plugin in another
// module can implement it; contributed through app.Registry.
// AddLedgerCitationObserver.
//
// Observation, never enforcement: the entry is already durable. Add-many.
// Called synchronously by the ledger writer after the store, with the
// producer's ctx and the entry without its body; the implementation MUST NOT
// panic or block (hand the entry to its own bounded worker) and MUST handle
// its own errors.
type LedgerCitationObserver interface {
	ObserveLedgerCitations(ctx context.Context, e LedgerEntry)
}

// MultiLedgerCitationObserver fans one entry out to several observers, so the
// call site stays a single nil check.
type MultiLedgerCitationObserver []LedgerCitationObserver

// ObserveLedgerCitations forwards to each observer in registration order.
func (m MultiLedgerCitationObserver) ObserveLedgerCitations(ctx context.Context, e LedgerEntry) {
	for _, o := range m {
		if o != nil {
			o.ObserveLedgerCitations(ctx, e)
		}
	}
}
