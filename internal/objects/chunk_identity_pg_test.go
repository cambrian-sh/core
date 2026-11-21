package objects_test

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/infrastructure/postgres"
	"github.com/cambrian-sh/core/internal/objects"
	"github.com/cambrian-sh/core/internal/ontology"
)

// The chunk's identity plane in its merge transaction (ENG-2435): mints
// through MergeChunk and links through Identity(...).PutLinks leave exactly
// what EnsureEntity and PutLink leave one at a time — handles, object rows,
// assertions, the created flags and every refusal — and a chunk that rolls
// back leaves no handle and no link behind.

const chunkVerbOwner, chunkVerbPlaced = "chunk_owned_by", "chunk_placed_by"

type chunkIdentityEnv struct {
	*env
	entities *postgres.PgEntityStore
	links    *postgres.PgLinkStore
}

func newChunkIdentityEnv(t *testing.T, nss ...string) *chunkIdentityEnv {
	t.Helper()
	e := newEnv(t, nss[0], []string{bulkKind}, bulkOrder())
	clean := func() {
		for _, ns := range nss {
			for _, q := range []string{
				`DELETE FROM links WHERE namespace_id = $1`,
				`DELETE FROM observations WHERE namespace_id = $1`,
				`DELETE FROM entities WHERE namespace_id = $1`,
				`DELETE FROM evidence WHERE namespace_id = $1`,
				`DELETE FROM ` + objects.TableName(bulkKind) + ` WHERE namespace_id = $1`,
			} {
				_, _ = e.pool.Exec(context.Background(), q, ns)
			}
		}
	}
	clean()
	t.Cleanup(clean)
	o, err := ontology.Load(e.ctx, e.pool, domain.OntologyDoc{Kinds: []domain.KindSpec{bulkOrder()}, Relations: []domain.RelationSpec{
		{Name: chunkVerbPlaced, Family: domain.LinkFamilyRelation},
		{Name: chunkVerbOwner, Family: domain.LinkFamilyRelation, Cardinality: domain.CardinalityOne},
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	e.onto, e.events = o, postgres.NewPgEventStore(e.pool, o)
	return &chunkIdentityEnv{env: e, entities: postgres.NewPgEntityStore(e.pool, o), links: postgres.NewPgLinkStore(e.pool, o)}
}

// chunkIdentity is one chunk's rows, mints and links in namespace ns: n
// orders, each minting itself and its customer (customers repeat across
// orders), linked order → customer; plus a repeated link (links_dedup), an
// undeclared verb, a mechanism above its ceiling, an unscoped mint, and two
// confirmed owners of one order under a single-valued verb (the second is
// refused).
func chunkIdentity(ns string, n int) ([]domain.TypedRow, []domain.Entity, []domain.Link) {
	t0 := time.Date(2026, 3, 1, 8, 0, 0, 0, time.UTC)
	ev := func(i int) domain.EvidenceID { return fixtureEvidenceID(fmt.Sprintf("%s-ev-%d", ns, i)) }
	var rows []domain.TypedRow
	var mints []domain.Entity
	var links []domain.Link
	link := func(i int, from, to, verb, mech, state string) domain.Link {
		return domain.Link{NamespaceID: ns, FromRef: domain.EntityRef(from), ToRef: domain.EntityRef(to), Relation: verb,
			State: state, Mechanism: mech, Producer: "test@1:chunk", EvidenceID: ev(i), AssertedBy: "ingress:chunk",
			AssertedAt: t0.Add(time.Duration(i) * time.Minute), SourceRef: fmt.Sprintf("ingress:chunk:SO-%d", i),
			Classification: []string{"ops"}}
	}
	for i := 0; i < n; i++ {
		order, customer := fmt.Sprintf("%s/O-%d", bulkKind, i), fmt.Sprintf("customer/C-%d", i%4)
		rows = append(rows, domain.TypedRow{Observation: &domain.Observation{
			NamespaceID: ns, EntityID: order, Predicate: "status", Value: domain.StatementValue{Type: "text", Text: "open", Predicate: "status"},
			OccurredAt: t0.Add(time.Duration(i) * time.Minute), Confidence: 1, EvidenceID: ev(i),
			SourceRef: fmt.Sprintf("erp:SO-%d:status@r1#r1", i), TimeBasis: domain.TimeBasisEvent,
			TypedRowClocks: domain.TypedRowClocks{MappingRevision: 1, SourceRevision: "r1"},
		}})
		for _, id := range []string{order, customer} {
			mints = append(mints, domain.Entity{ID: id, NamespaceID: ns, FirstSeenEvidence: ev(i), FirstSeenClassification: []string{"ops"}})
		}
		links = append(links, link(i, order, customer, chunkVerbPlaced, domain.LinkMechanismRecord, domain.LinkStateConfirmed))
	}
	mints = append(mints, domain.Entity{ID: "C-unscoped", NamespaceID: ns, FirstSeenEvidence: ev(0)})
	links = append(links,
		links[0], // the same assertion again: links_dedup
		link(1, bulkKind+"/O-1", "customer/C-1", "chunk_undeclared", domain.LinkMechanismRecord, domain.LinkStateConfirmed),
		link(2, bulkKind+"/O-2", "customer/C-2", chunkVerbPlaced, domain.LinkMechanismScored, domain.LinkStateConfirmed),
		link(3, bulkKind+"/O-3", "customer/C-3", chunkVerbOwner, domain.LinkMechanismRecord, domain.LinkStateConfirmed),
		link(4, bulkKind+"/O-3", "customer/C-0", chunkVerbOwner, domain.LinkMechanismRecord, domain.LinkStateConfirmed),
	)
	return rows, mints, links
}

func (e *chunkIdentityEnv) seedEvidence(ns string, n int) {
	e.t.Helper()
	for i := 0; i < n; i++ {
		id := string(fixtureEvidenceID(fmt.Sprintf("%s-ev-%d", ns, i)))
		if _, err := e.pool.Exec(e.ctx, `INSERT INTO evidence (id, namespace_id, source_id, source_key, content_hash, classification)
			VALUES (evidence_id_key($1),$2,'erp',$1,'sha256:test','{ops}')`, id, ns); err != nil {
			e.t.Fatal(err)
		}
	}
}

func refusedAt(errs []error) string {
	var out []string
	for i, err := range errs {
		if err != nil {
			out = append(out, fmt.Sprintf("%d:%v", i, errors.Is(err, domain.ErrLinkRefused)))
		}
	}
	return strings.Join(out, ",")
}

func TestPg_ChunkIdentityEqualsOneAtATime(t *testing.T) {
	const nsA, nsB = "chunkida", "chunkidb"
	e := newChunkIdentityEnv(t, nsA, nsB)
	const n = 12
	e.seedEvidence(nsA, n)
	e.seedEvidence(nsB, n)

	// A: the per-record path's order — the rows, then each mint, then each link.
	rowsA, mintsA, linksA := chunkIdentity(nsA, n)
	for i, r := range rowsA {
		if _, err := e.events.RecordObservation(e.ctx, *r.Observation); err != nil {
			t.Fatalf("row %d: %v", i, err)
		}
	}
	mintedA, mintErrsA := make([]bool, len(mintsA)), make([]error, len(mintsA))
	for i, m := range mintsA {
		mintedA[i], mintErrsA[i] = e.entities.EnsureEntity(e.ctx, m)
	}
	createdA, linkErrsA := make([]bool, len(linksA)), make([]error, len(linksA))
	for i, l := range linksA {
		createdA[i], linkErrsA[i] = e.links.PutLink(e.ctx, l)
	}

	// B: one transaction.
	rowsB, mintsB, linksB := chunkIdentity(nsB, n)
	var merged domain.ChunkMerge
	var createdB []bool
	var linkErrsB []error
	err := e.events.InTypedRowTx(e.ctx, func(ctx context.Context, tx domain.TypedRowTx) error {
		var err error
		if merged, err = tx.MergeChunk(ctx, rowsB, mintsB); err != nil {
			return err
		}
		id, err := tx.Identity(e.links)
		if err != nil {
			return err
		}
		// The transaction sees its own mints.
		if _, found, err := id.GetEntity(ctx, nsB, "customer/C-1"); err != nil || !found {
			return fmt.Errorf("GetEntity in the chunk = %v, %v; want its own mint", found, err)
		}
		if hits, err := id.ResolveEntityByLocal(ctx, nsB, "C-2", 8); err != nil || len(hits) != 1 {
			return fmt.Errorf("ResolveEntityByLocal in the chunk = %v, %v; want its own mint", hits, err)
		}
		createdB, linkErrsB, err = id.PutLinks(ctx, linksB)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}

	if a, b := fmt.Sprint(mintedA), fmt.Sprint(merged.Minted); a != b {
		t.Errorf("created mints: one at a time %s, chunk %s", a, b)
	}
	if a, b := refusedAt(mintErrsA), refusedAt(merged.MintErrs); a != b || a == "" {
		t.Errorf("mint refusals: one at a time %q, chunk %q (want the unscoped id)", a, b)
	}
	if a, b := fmt.Sprint(createdA), fmt.Sprint(createdB); a != b {
		t.Errorf("created links: one at a time %s, chunk %s", a, b)
	}
	if a, b := refusedAt(linkErrsA), refusedAt(linkErrsB); a != b || strings.Count(a, ":true") != 3 {
		t.Errorf("link refusals: one at a time %q, chunk %q (want the undeclared verb, the ceiling, the second owner)", a, b)
	}

	learned := regexp.MustCompile(`"(learned_at|created_at|recorded_at|updated_at)": "[^"]*"`)
	linkID := regexp.MustCompile(`"id": "lnk_[0-9a-f-]+"`)
	obsID := regexp.MustCompile(`"id": "o[0-9]+"`)
	// Each namespace cites its own evidence ids (uuids derived from the
	// namespaced fixture name, D17 step 3): normalised like the namespace.
	evNorm := map[string]*strings.Replacer{nsA: fixtureEvidenceNormaliser(nsA, n), nsB: fixtureEvidenceNormaliser(nsB, n)}
	dump := func(ns, q string) string {
		rs, err := e.pool.Query(e.ctx, q, ns)
		if err != nil {
			t.Fatal(err)
		}
		defer rs.Close()
		var b strings.Builder
		for rs.Next() {
			var line string
			if err := rs.Scan(&line); err != nil {
				t.Fatal(err)
			}
			line = learned.ReplaceAllString(strings.ReplaceAll(evNorm[ns].Replace(line), ns, "NS"), `"$1": "T"`)
			b.WriteString(obsID.ReplaceAllString(linkID.ReplaceAllString(line, `"id": "L"`), `"id": "O"`) + "\n")
		}
		return b.String()
	}
	for name, q := range map[string]string{
		"entities": `SELECT to_jsonb(x)::text FROM entities x WHERE namespace_id = $1 ORDER BY id`,
		"links": `SELECT (to_jsonb(x) - 'decl_version')::text FROM links x WHERE namespace_id = $1
			ORDER BY from_ref, to_ref, relation, mechanism, source_ref`,
		"objects": `SELECT (to_jsonb(t) - 'updated_at')::text FROM ` + objects.TableName(bulkKind) + ` t WHERE namespace_id = $1 ORDER BY entity_id`,
	} {
		a, b := dump(nsA, q), dump(nsB, q)
		if a != b {
			t.Errorf("%s differ between one at a time and the chunk:\nA:\n%.2000s\nB:\n%.2000s", name, a, b)
		}
		if a == "" {
			t.Errorf("%s: nothing written", name)
		}
	}

	// The same chunk again creates nothing.
	err = e.events.InTypedRowTx(e.ctx, func(ctx context.Context, tx domain.TypedRowTx) error {
		m, err := tx.MergeChunk(ctx, rowsB, mintsB)
		if err != nil {
			return err
		}
		id, err := tx.Identity(e.links)
		if err != nil {
			return err
		}
		created, _, err := id.PutLinks(ctx, linksB)
		for i, c := range append(m.Minted, created...) {
			if c {
				t.Errorf("a repeated chunk created again (flag %d)", i)
			}
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

// A chunk that rolls back takes its handles and links with it; a LinkStore
// other than the kernel's is refused.
func TestPg_ChunkIdentityRollsBackWithTheChunk(t *testing.T) {
	const ns = "chunkidrb"
	e := newChunkIdentityEnv(t, ns)
	e.seedEvidence(ns, 4)
	rows, mints, links := chunkIdentity(ns, 4)
	boom := errors.New("the chunk fails after its links")
	err := e.events.InTypedRowTx(e.ctx, func(ctx context.Context, tx domain.TypedRowTx) error {
		if _, err := tx.MergeChunk(ctx, rows, mints); err != nil {
			return err
		}
		if _, err := tx.Identity(notKernelLinks{}); err == nil {
			t.Error("Identity accepted a LinkStore that is not the kernel's")
		}
		id, err := tx.Identity(e.links)
		if err != nil {
			return err
		}
		if _, _, err := id.PutLinks(ctx, links); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("chunk = %v, want the injected failure", err)
	}
	for _, table := range []string{"observations", "entities", "links"} {
		var got int
		if err := e.pool.QueryRow(e.ctx, `SELECT count(*) FROM `+table+` WHERE namespace_id = $1`, ns).Scan(&got); err != nil || got != 0 {
			t.Errorf("%s after a rolled-back chunk = %d (%v), want 0", table, got, err)
		}
	}
}

type notKernelLinks struct{ domain.LinkStore }

// Chunks minting the same handles in parallel, beside live one-at-a-time
// mints of them, finish without a deadlock: the chunk inserts its handles
// before it takes any object lock, as EnsureEntity does.
func TestPg_ChunkMintsDoNotDeadlockWithLiveMints(t *testing.T) {
	const ns = "chunkidlock"
	e := newChunkIdentityEnv(t, ns)
	const n, workers = 8, 4
	e.seedEvidence(ns, n*workers)
	var wg sync.WaitGroup
	errs := make(chan error, 2*workers)
	for w := 0; w < workers; w++ {
		wg.Add(2)
		go func(w int) { // a chunk: its own orders, the shared customers
			defer wg.Done()
			var rows []domain.TypedRow
			var mints []domain.Entity
			for i := 0; i < n; i++ {
				k := w*n + i
				order := fmt.Sprintf("%s/O-%d", bulkKind, k)
				rows = append(rows, domain.TypedRow{Observation: &domain.Observation{
					NamespaceID: ns, EntityID: order, Predicate: "status", Value: domain.StatementValue{Type: "text", Text: "open", Predicate: "status"},
					OccurredAt: time.Date(2026, 3, 1, 8, k, 0, 0, time.UTC), Confidence: 1, EvidenceID: fixtureEvidenceID(fmt.Sprintf("%s-ev-%d", ns, k)),
					SourceRef: fmt.Sprintf("erp:SO-%d:status@r1", k), TimeBasis: domain.TimeBasisEvent,
				}})
				// Customers in a worker-dependent order, and one order of
				// another worker's, which that worker writes rows for.
				mints = append(mints,
					domain.Entity{ID: order, NamespaceID: ns},
					domain.Entity{ID: fmt.Sprintf("customer/C-%d", (i+w)%n), NamespaceID: ns},
					domain.Entity{ID: fmt.Sprintf("%s/O-%d", bulkKind, ((w+1)%workers)*n+i), NamespaceID: ns})
			}
			errs <- e.events.InTypedRowTx(e.ctx, func(ctx context.Context, tx domain.TypedRowTx) error {
				_, err := tx.MergeChunk(ctx, rows, mints)
				return err
			})
		}(w)
		go func(w int) { // live mints of the same handles, one at a time
			defer wg.Done()
			for i := n - 1; i >= 0; i-- {
				for _, id := range []string{fmt.Sprintf("customer/C-%d", i), fmt.Sprintf("%s/O-%d", bulkKind, w*n+i)} {
					if _, err := e.entities.EnsureEntity(e.ctx, domain.Entity{ID: id, NamespaceID: ns}); err != nil {
						errs <- err
						return
					}
				}
			}
			errs <- nil
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("parallel chunk and live mints: %v", err)
		}
	}
	var handles int
	if err := e.pool.QueryRow(e.ctx, `SELECT count(*) FROM entities WHERE namespace_id = $1`, ns).Scan(&handles); err != nil || handles != n*workers+n {
		t.Fatalf("handles = %d (%v), want %d", handles, err, n*workers+n)
	}
}
