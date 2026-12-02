package app

import (
	"context"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/authz"
	"github.com/cambrian-sh/core/internal/evidence"
	"github.com/cambrian-sh/core/internal/infrastructure/postgres"
	"github.com/cambrian-sh/core/internal/objects"
	"github.com/cambrian-sh/core/internal/ontology"
	"github.com/cambrian-sh/core/internal/ontologyevents"
	"github.com/cambrian-sh/core/internal/substrate/operator"
	"github.com/cambrian-sh/core/internal/telemetry"
)

// Substrate is the knowledge substrate's store set over one Postgres pool:
// evidence, typed events and observations, knowledge items, the identity plane
// and the ONE fenced query plane over all of them (ADR-0105/0106/0108/0111/0128).
//
// It is the single composition point for these stores. The kernel builds them
// through NewSubstrate in bootstrapKernel and nowhere else, and a test in another
// module (premium's end-to-end tests, ADR-0147 D15) builds them through the
// same function — so there is no second construction path to drift from the
// kernel's. Exported because premium cannot import internal/infrastructure/postgres.
//
// The stores here are the substrate's own: enforcement of who may read what is
// the query plane's (every read takes a TagPredicate) and the authorizer's on
// the plugin seams, exactly as when the kernel wires them.
type Substrate struct {
	Evidence  *postgres.PgEvidenceStore
	Events    *postgres.PgEventStore
	Knowledge *postgres.PgKnowledgeStore
	Entities  *postgres.PgEntityStore
	Links     *postgres.PgLinkStore
	Query     *postgres.PgQueryPlane
	// IdentityScans is the background identity producers' read port
	// (domain.IdentityScanSource, ENG-1393): namespace-wide paged scans with the
	// retirement rule and the access fence applied inside, so premium's producers
	// never read substrate tables with their own SQL.
	IdentityScans *postgres.PgIdentityScanSource
	// Objects reads the per-kind object tables (ADR-0149 D6 ListObjects, D7
	// GetObject); plugins reach it only through ObjectsSeam.
	Objects *objects.Reader
	// StudyObjects is the study layer's object reader (ADR-0185 D2, owner
	// decision W2): the same reader built WithCandidateLinks, so its
	// point-in-time reads also admit never-retracted candidate links with
	// their state and confidence. Plugins reach it only through
	// StudyObjectsSeam (KernelServices.StudyObjects); nothing else reads it.
	StudyObjects *objects.Reader
	// ModelValues answers the model values every object read carries
	// (ADR-0165 D13, ENG-2637), joined after the access fence by
	// authz.ModelValuedObjects in ObjectsSeam and objectReads. nil = none
	// (domain.NoObjectModelValues). The kernel sets it once at boot from
	// Registry.SetObjectModelValueSource; it is no access control — the fence
	// is the decorator's, built from each reader's predicate.
	ModelValues domain.ObjectModelValueSource
	// ClockBackfill fills the typed-row clocks of rows written before
	// migration 0068 (ADR-0161 D11). The kernel runs it once in the
	// background at boot (bootServer); a finished database costs two reads.
	ClockBackfill *postgres.PgTypedRowClockBackfill
	// Coverage is the source history coverage store (ADR-0161 D7); plugins
	// reach it as KernelServices.SourceCoverage.
	Coverage *postgres.PgSourceCoverageStore
	// Conformance is the conformance storage port (ADR-0161 D3): the
	// characteristics and their evaluations; plugins reach it as
	// KernelServices.Conformance.
	Conformance *postgres.PgConformanceStore
	// OntologyOutbox is the read side of the ontology change outbox (ADR-0168
	// D1): every evidence-backed write fills it in its own transaction, and
	// the kernel's relay (OntologyRelay) drains it onto the signal bus.
	OntologyOutbox *postgres.PgOntologyOutbox
}

// OntologyRelay composes the ontology change relay over this substrate's
// outbox and the given signal receiver (ADR-0168 D1). The single
// construction path: the kernel starts it at boot, premium's end-to-end
// tests drive the same relay.
func (s *Substrate) OntologyRelay(receiver domain.SignalReceiver) (*ontologyevents.Relay, error) {
	return ontologyevents.NewRelay(s.OntologyOutbox, receiver, slog.Default())
}

// ObjectsSeam is the plugin seam over s.Objects (KernelServices.Objects): it
// runs as a principal whose predicate authorizer resolves.
func (s *Substrate) ObjectsSeam(authorizer domain.Authorizer) domain.Objects {
	return authz.ScopedObjects(authorizer, s.objectReads(), slog.Default())
}

// StudyObjectsSeam is the plugin seam over s.StudyObjects
// (KernelServices.StudyObjects, ADR-0185 D2): the same principal-scoped seam
// as ObjectsSeam, over the reader whose point-in-time reads also admit
// candidate links. Only the study layer's dataset builds and previews use it.
func (s *Substrate) StudyObjectsSeam(authorizer domain.Authorizer) domain.Objects {
	return authz.ScopedObjects(authorizer, s.studyObjectReads(), slog.Default())
}

// HistoryLoadsSeam is the plugin seam over s.Objects's history-load read
// (KernelServices.HistoryLoads, ENG-3359; ADR-0192 D4): per source and
// property of a kind, the observations from declared history loads the
// principal may see. nil when the reader is missing (no Postgres): a caller
// then has no history-load facts and says so.
func (s *Substrate) HistoryLoadsSeam(authorizer domain.Authorizer) domain.ObjectHistoryLoads {
	if s.Objects == nil {
		return nil
	}
	if authorizer == nil {
		authorizer = domain.AllowAllAuthorizer{}
	}
	seam, err := authz.ScopedHistoryLoads(authorizer, s.Objects, slog.Default())
	if err != nil {
		slog.Error("ENG-3359: no history-load seam", "err", err)
		return nil
	}
	return seam
}

func (s *Substrate) studyObjectReads() authz.ObjectsStore {
	store, err := authz.ModelValuedObjects(s.StudyObjects, objectModelValuesOrDefault(s.ModelValues), slog.Default())
	if err != nil {
		slog.Error("ENG-2637: study object reads without model values", "err", err)
		return s.StudyObjects
	}
	return store
}

// objectReads is the object reader every read path uses (the plugin seam and
// company_records): s.Objects with s.ModelValues joined after the fence
// (ADR-0165 D13). Without a source it is s.Objects itself.
func (s *Substrate) objectReads() authz.ObjectsStore {
	store, err := authz.ModelValuedObjects(s.Objects, objectModelValuesOrDefault(s.ModelValues), slog.Default())
	if err != nil {
		// Only a nil reader refuses; the seam then reads that nil reader
		// exactly as before (and its callers see the same failure).
		slog.Error("ENG-2637: object reads without model values", "err", err)
		return s.Objects
	}
	return store
}

// NewSubstrate composes the substrate over pool. kinds yields the knowledge kind
// registry (ADR-0110) and relations the link-verb registry (five-planes step 2)
// for a namespace: the kernel passes its live ontology (ADR-0149 D2), a test or a
// tool may pass fixed registries. Either way they were validated by their own
// constructors before they get here.
//
// repair are the plugins' "inputs repaired" participants (Registry.
// AddInputsRepairedParticipant): a mapping repair's retirement marks their
// records in its own transaction, as it marks run-ledger entries (ADR-0161 D10).
func NewSubstrate(pool *pgxpool.Pool, kinds domain.KindSource, relations domain.RelationSource, repair ...domain.InputsRepairedParticipant) *Substrate {
	s := &Substrate{
		Evidence:  postgres.NewPgEvidenceStore(pool),
		Events:    postgres.NewPgEventStore(pool, kinds, postgres.WithRepairParticipants(repair...)),
		Knowledge: postgres.NewPgKnowledgeStore(pool, kinds),
		Entities:  postgres.NewPgEntityStore(pool, kinds),
		Links:     postgres.NewPgLinkStore(pool, relations),

		IdentityScans: postgres.NewPgIdentityScanSource(pool),
		ClockBackfill: postgres.NewPgTypedRowClockBackfill(pool, slog.Default()),
		Coverage:      postgres.NewPgSourceCoverageStore(pool),
		Conformance:   postgres.NewPgConformanceStore(pool),

		OntologyOutbox: postgres.NewPgOntologyOutbox(pool),
	}
	s.Query = postgres.NewPgQueryPlane(pool, s.Events, s.Knowledge, s.Evidence, s.Links, s.Entities, relations)
	// Read metrics (ENG-2693): OTel instruments on the global provider
	// initTelemetry installs; disabled (free) when no exporter is configured.
	s.Objects = objects.NewReader(pool, kinds, relations, objects.WithReadRecorder(telemetry.NewObjectReadMetrics(nil)))
	// ADR-0185 D2: the one reader whose link mode admits candidates, built
	// here and reached only through StudyObjectsSeam.
	s.StudyObjects = objects.NewReader(pool, kinds, relations, objects.WithReadRecorder(telemetry.NewObjectReadMetrics(nil)),
		objects.WithCandidateLinks())
	return s
}

// LinkReview is the operator plane's review lane over this substrate (contract
// 0098 row-level, 0109 pair-level; ENG-2030): the review inbox and the pair
// inbox read through the query plane at the operator plane's scope, and the
// confirm/reject writes guarded by the same per-row judgement. The single
// construction of the lane — the kernel binds it to the operator console, and
// premium's end-to-end tests drive the same adapter (the NewSubstrate rule).
// observers hear every durable confirmation and every retraction of a confirmed
// link (Registry.AddLinkObserver, ENG-2419, ENG-2433); nil ones are skipped.
func (s *Substrate) LinkReview(observers ...domain.LinkObserver) operator.LinkWriter {
	var fan domain.MultiLinkObserver
	for _, o := range observers {
		if o != nil {
			fan = append(fan, o)
		}
	}
	w := linkWriteSource{links: s.Links, review: s.Query, pairs: s.Links}
	if s.Links != nil {
		w.retracts = s.Links // a nil *PgLinkStore would be a non-nil interface
	}
	if len(fan) > 0 {
		w.observer = fan
	}
	return w
}

// Ontology is the live ontology declarations as the kernel composes them
// (ADR-0149 D2): Live is what the substrate stores take (NewSubstrate's kinds and
// relations), Seam is what plugins get (KernelServices.Ontology), with the
// violations report scoped by the authorizer. Packages is what the premium
// package manager gets (KernelServices.OntologyPackages, ADR-0172 D11): Apply
// with pack@version provenance and the provenance reads.
type Ontology struct {
	Live     *ontology.Ontology
	Seam     domain.Ontology
	Packages domain.OntologyPackages
	// Rebuilds waits for the object-table rebuilds a change started
	// (ENG-1114; the operator's explicit wait option).
	Rebuilds domain.OntologyRebuilds
}

// LoadOntology seeds and loads the live declarations over pool: seed is what code
// and config declare at boot, authorities the resolution policies kinds may name.
// The single construction path, used by bootstrapKernel and by premium's
// end-to-end tests alike (the NewSubstrate rule).
//
// opts reach ontology.Load: the kernel boot passes
// ontology.WithBackgroundRebuilds and runs Live.Rebuilds() as a lifecycle, so
// a change that makes a large object table stale returns before the table is
// rebuilt (ENG-1114); without it the rebuild runs before Load and Apply return.
func LoadOntology(ctx context.Context, pool *pgxpool.Pool, seed domain.OntologyDoc,
	authorities []domain.ResolutionAuthority, authorizer domain.Authorizer, opts ...ontology.LoadOption) (Ontology, error) {
	live, err := ontology.Load(ctx, pool, seed, authorities, opts...)
	if err != nil {
		return Ontology{}, err
	}
	return Ontology{Live: live, Seam: authz.ScopedOntology(authorizer, live, slog.Default()), Packages: live, Rebuilds: live}, nil
}

// BackgroundRebuilds is the LoadOntology option the kernel boot passes
// (ontology.WithBackgroundRebuilds, ENG-1114), for callers outside core that
// compose the substrate the way the boot does (premium's end-to-end tests):
// stale object tables rebuild on Live.Rebuilds() once it is started.
func BackgroundRebuilds() ontology.LoadOption { return ontology.WithBackgroundRebuilds() }

// Ingestor composes evidence capture over this substrate (ADR-0105): the bytes
// go to blobs, the row and its outbox item to the evidence store.
func (s *Substrate) Ingestor(blobs domain.ContentStore) (*evidence.Ingestor, error) {
	return evidence.NewIngestor(blobs, s.Evidence)
}

// Consumer composes the transformation stage (ADR-0108 D3): it drains the
// evidence outbox through the given transformers.
func (s *Substrate) Consumer(blobs domain.ContentStore, transformers []domain.EvidenceTransformer) (*evidence.Consumer, error) {
	return evidence.NewConsumer(s.Evidence, blobs, transformers, slog.Default())
}
