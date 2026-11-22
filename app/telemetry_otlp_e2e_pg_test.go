package app

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric/noop"
	collectormetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	"google.golang.org/protobuf/proto"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/config"
	"github.com/cambrian-sh/core/internal/ontology"
	"github.com/cambrian-sh/core/internal/testing/pgscratch"
)

// otlpReceiver is an in-process OTLP/HTTP metrics receiver: it decodes every
// export and keeps, per metric name, the attribute sets of its data points.
type otlpReceiver struct {
	mu    sync.Mutex
	paths []string
	seen  map[string][]map[string]string
}

func (rc *otlpReceiver) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var req collectormetrics.ExportMetricsServiceRequest
	if err := proto.Unmarshal(body, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	rc.mu.Lock()
	defer rc.mu.Unlock()
	rc.paths = append(rc.paths, r.URL.Path)
	for _, rm := range req.GetResourceMetrics() {
		for _, sm := range rm.GetScopeMetrics() {
			for _, m := range sm.GetMetrics() {
				var dps []map[string]string
				switch {
				case m.GetHistogram() != nil:
					for _, dp := range m.GetHistogram().GetDataPoints() {
						dps = append(dps, kv(dp.GetAttributes()))
					}
				case m.GetSum() != nil:
					for _, dp := range m.GetSum().GetDataPoints() {
						dps = append(dps, kv(dp.GetAttributes()))
					}
				}
				rc.seen[m.GetName()] = append(rc.seen[m.GetName()], dps...)
			}
		}
	}
	w.Header().Set("Content-Type", "application/x-protobuf")
	out, _ := proto.Marshal(&collectormetrics.ExportMetricsServiceResponse{}) // an empty message always marshals
	_, _ = w.Write(out)                                                       // best-effort test response
}

func kv(attrs []*commonpb.KeyValue) map[string]string {
	out := map[string]string{}
	for _, a := range attrs {
		out[a.GetKey()] = a.GetValue().GetStringValue()
	}
	return out
}

// ENG-2693 end to end: telemetry.otlp_endpoint through the real init path
// (initTelemetry), the real substrate's object reader, a current and an as-of
// GetObject, and the export decoded by an in-process OTLP/HTTP receiver.
func TestPg_OTLPExport_CarriesObjectReadMetrics(t *testing.T) {
	pgscratch.Migrated(t)
	pool, ctx := pgscratch.Pool(t, "otlp_export_test", pgscratch.Options{Shadow: true, AsyncCommit: true,
		Migrations: []string{"0040_ontology_declarations.sql", "0041_ontology_drafts.sql"}})
	const kind, src = "eng2693_order", "eng2693-otlp-export"
	clean := func() {
		c := context.WithoutCancel(ctx)
		for _, q := range []string{
			`DELETE FROM observations WHERE evidence_id IN (SELECT id FROM evidence WHERE source_id = $1)`,
			`DELETE FROM evidence_outbox WHERE evidence_id IN (SELECT id FROM evidence WHERE source_id = $1)`,
			`DELETE FROM entities WHERE entity_id LIKE 'eng2693_order/%'`,
			`DELETE FROM evidence WHERE source_id = $1`,
		} {
			_, _ = pool.Exec(c, q, src) // best-effort cleanup of this test's rows
		}
	}
	clean()
	t.Cleanup(clean)

	rc := &otlpReceiver{seen: map[string][]map[string]string{}}
	srv := httptest.NewServer(rc)
	t.Cleanup(srv.Close)
	cfg := config.DefaultConfig()
	cfg.Telemetry.OTLPEndpoint = srv.URL // no path: the exporter must post to /v1/metrics
	cfg.Telemetry.MetricsExportIntervalSeconds = 3600
	if !cfg.Telemetry.MetricsExportEnabled() {
		t.Fatal("otlp_endpoint does not count as an exporter")
	}
	tp, mp := initTelemetry(ctx, cfg)
	if mp == nil || tp == nil {
		t.Fatal("otlp_endpoint did not switch telemetry on")
	}
	t.Cleanup(func() {
		_ = mp.Shutdown(context.Background()) // best-effort: the test's provider
		_ = tp.Shutdown(context.Background())
		otel.SetMeterProvider(noop.NewMeterProvider())
	})

	o, err := ontology.Load(ctx, pool, domain.OntologyDoc{Kinds: []domain.KindSpec{{Kind: kind, Table: true,
		Predicates: map[string]domain.ValueSpec{"status": {Type: "text"}}}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	sub := NewSubstrate(pool, o, o) // after initTelemetry, as the boot orders it
	order := kind + "/1"
	ev, _, err := sub.Evidence.Insert(ctx, domain.Evidence{NamespaceID: "default", SourceID: src, SourceKey: "o1",
		IngestedAt: time.Now().UTC(), ContentHash: domain.CID("sha256:eng2693-o1"), Classification: []string{"scope-orders"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sub.Events.RecordObservation(ctx, domain.Observation{NamespaceID: "default", EntityID: order,
		Predicate: "status", Value: domain.StatementValue{Type: "text", Text: "open"}, OccurredAt: time.Now().UTC().Add(-time.Hour),
		Confidence: 1, EvidenceID: ev, SourceRef: src + ":o1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := sub.Objects.Get(ctx, domain.ScopeMaintenance, "default", order); err != nil {
		t.Fatal(err)
	}
	if _, err := sub.Objects.GetAsOf(ctx, domain.ScopeMaintenance, "default", order,
		domain.ObjectAsOf{At: time.Now().UTC().Add(time.Minute), View: domain.ObjectViewKnown}); err != nil {
		t.Fatal(err)
	}
	if err := mp.ForceFlush(ctx); err != nil {
		t.Fatalf("export to the receiver: %v", err)
	}

	rc.mu.Lock()
	defer rc.mu.Unlock()
	if len(rc.paths) == 0 || rc.paths[0] != "/v1/metrics" {
		t.Fatalf("exports posted to %v, want /v1/metrics", rc.paths)
	}
	want := map[string]bool{"point/current": false, "point/known": false}
	for _, a := range rc.seen["cambrian_object_read_duration_seconds"] {
		if a["kind"] == kind && a["namespace"] == "default" && a["outcome"] == "ok" {
			want[a["shape"]+"/"+a["view"]] = true
		}
	}
	for k, ok := range want {
		if !ok {
			t.Errorf("no %s read in the export; got %v", k, rc.seen["cambrian_object_read_duration_seconds"])
		}
	}
	found := false
	for _, a := range rc.seen["cambrian_object_read_candidates_total"] {
		found = found || (a["view"] == "known" && a["kind"] == kind)
	}
	if !found {
		t.Errorf("no candidates count for the as-of read; got %v", rc.seen["cambrian_object_read_candidates_total"])
	}
	stmt := false
	for _, a := range rc.seen["cambrian_object_read_statement_duration_seconds"] {
		stmt = stmt || (a["family"] == "observations" && a["view"] == "known" && a["shape"] == "point")
	}
	if !stmt {
		t.Errorf("no observations statement timing for the as-of read; got %v", rc.seen["cambrian_object_read_statement_duration_seconds"])
	}
}
