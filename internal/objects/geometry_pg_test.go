package objects_test

import (
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/objects"
)

// ADR-0175 D7 (ENG-2785): a geometry property end to end over real
// Postgres. Observation and knowledge-item writes keep the shape's canonical
// text with its format and reference system (history, object row, Get);
// a value core refuses is not stored; a list may ask only whether a shape is
// present, never sort or compare by it.
func TestPg_GeometryPropertyEndToEnd(t *testing.T) {
	const kind = "geostop"
	e := newEnv(t, "geo-test", []string{kind}, domain.KindSpec{Kind: kind, Table: true, Predicates: map[string]domain.ValueSpec{
		"location": {Type: domain.ValueTypeGeometry},
		"name":     {Type: "text"},
	}})
	geo := func(s string) domain.StatementValue {
		return domain.StatementValue{Type: domain.ValueTypeGeometry, Geometry: s}
	}
	ev := e.evidence("ev-geo-a", "gtfs")
	e.mustObserve(kind+"/S-1", "location", geo(`{"format":"geojson","crs":"EPSG:4326","data":{"type": "Point", "coordinates": [28.97, 41.01]}}`), 0, ev, "s1")
	e.mustObserve(kind+"/S-2", "location", geo(`{"format":"wkt","crs":"local:depot-b","data":"  POINT (12 4) "}`), 0, ev, "s2")
	e.mustObserve(kind+"/S-3", "name", domain.StatementValue{Type: "text", Text: "no shape yet"}, 0, ev, "s3")
	for i, bad := range []string{
		`{"format":"wkt","data":"POINT (1 2)"}`,
		`{"format":"geojson","crs":"EPSG:3857","data":{"type":"Point","coordinates":[1,2]}}`,
	} {
		if err := e.observe(kind+"/S-9", "location", geo(bad), 0, ev, "bad"+string(rune('a'+i))); err == nil {
			t.Fatalf("an invalid geometry was stored: %s", bad)
		}
	}
	if err := e.assert(kind, kind+"/S-4", "gtfs", 0, "k4", domain.StatementValue{Predicate: "location", Type: domain.ValueTypeGeometry,
		Geometry: `{"format":"wkt","crs":"EPSG:32635","data":"LINESTRING (666000 4540000, 666100 4540050)"}`}); err != nil {
		t.Fatalf("a geometry knowledge item: %v", err)
	}

	want1 := `{"format":"geojson","crs":"EPSG:4326","data":"{\"type\":\"Point\",\"coordinates\":[28.97,41.01]}"}`
	hist, err := e.events.History(e.ctx, e.ns, kind+"/S-1", "location", time.Time{}, time.Now().Add(time.Hour))
	if err != nil || len(hist) != 1 || hist[0].Value.Geometry != want1 || hist[0].Value.Text != "" {
		t.Fatalf("history: %+v %v", hist, err)
	}
	r := objects.NewReader(e.pool, e.onto, e.onto)
	scope := domain.ScopeMaintenance
	for id, want := range map[string]string{
		kind + "/S-1": want1,
		kind + "/S-2": `{"format":"wkt","crs":"local:depot-b","data":"POINT (12 4)"}`,
		kind + "/S-4": `{"format":"wkt","crs":"EPSG:32635","data":"LINESTRING (666000 4540000, 666100 4540050)"}`,
	} {
		view, err := r.Get(e.ctx, scope, e.ns, id)
		if err != nil {
			t.Fatal(err)
		}
		if len(view.Properties) != 1 || view.Properties[0].Value.Type != domain.ValueTypeGeometry || view.Properties[0].Value.Geometry != want {
			t.Fatalf("%s = %+v, want %s", id, view.Properties, want)
		}
		if _, err := domain.ParseGeometry(view.Properties[0].Value.Geometry); err != nil {
			t.Fatalf("%s read back an invalid geometry: %v", id, err)
		}
	}
	// Present or not is the one question a list asks of a shape.
	res, err := r.List(e.ctx, scope, domain.ObjectsQuery{Namespace: e.ns, Kind: kind,
		Where: []domain.ObjectCondition{{Property: "location", Op: domain.ObjectOpIsNull}}})
	if err != nil || len(res.Rows) != 1 || res.Rows[0].EntityID != kind+"/S-3" {
		t.Fatalf("objects without a shape: %+v %v", res.Rows, err)
	}
	for name, q := range map[string]domain.ObjectsQuery{
		"compare": {Namespace: e.ns, Kind: kind, Where: []domain.ObjectCondition{{Property: "location", Op: domain.ObjectOpEq,
			Values: []domain.StatementValue{geo(want1)}}}},
		"sort":  {Namespace: e.ns, Kind: kind, OrderBy: []domain.ObjectOrder{{Property: "location"}}},
		"group": {Namespace: e.ns, Kind: kind, GroupBy: []string{"location"}, Metrics: []domain.ObjectMetric{{Fn: domain.ObjectMetricCount}}},
	} {
		if _, err := r.List(e.ctx, scope, q); err == nil {
			t.Fatalf("a %s by geometry was answered", name)
		}
	}
}
