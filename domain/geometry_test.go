package domain

import (
	"errors"
	"strings"
	"testing"
)

// U5, geometry part (ADR-0175 D7; ENG-2785): a value without a reference
// system is refused; GeoJSON outside WGS84 is refused; WKT in a local frame
// is accepted. Core checks format, reference system and size only.
func TestGeometry_U5_FormatAndReferenceSystem(t *testing.T) {
	cases := []struct {
		name string
		g    Geometry
		want string // "" = accepted
	}{
		{"geojson in wgs84", Geometry{Format: "geojson", CRS: "EPSG:4326", Data: `{"type":"Point","coordinates":[28.97,41.01]}`}, ""},
		{"wkt in a local frame", Geometry{Format: "wkt", CRS: "local:depot-b", Data: "LINESTRING (0 0, 10 0, 10 5)"}, ""},
		{"wkt in utm", Geometry{Format: "wkt", CRS: "EPSG:32635", Data: "POINT Z (666000 4540000 30)"}, ""},
		{"no reference system", Geometry{Format: "wkt", Data: "POINT (1 2)"}, "reference system is required"},
		{"geojson without one", Geometry{Format: "geojson", Data: `{"type":"Point","coordinates":[1,2]}`}, "only in WGS84"},
		{"geojson outside wgs84", Geometry{Format: "geojson", CRS: "EPSG:3857", Data: `{"type":"Point","coordinates":[1,2]}`}, "only in WGS84"},
		{"wkt in wgs84", Geometry{Format: "wkt", CRS: "EPSG:4326", Data: "POINT (1 2)"}, "is GeoJSON"},
		{"bad crs", Geometry{Format: "wkt", CRS: "UTM35", Data: "POINT (1 2)"}, "neither EPSG"},
		{"no format", Geometry{CRS: "EPSG:4326", Data: "{}"}, "format is required"},
		{"unknown format", Geometry{Format: "kml", CRS: "EPSG:4326", Data: "<x/>"}, "unknown format"},
		{"not wkt", Geometry{Format: "wkt", CRS: "local:a", Data: "hello"}, "not WKT"},
		{"geojson feature", Geometry{Format: "geojson", CRS: "EPSG:4326", Data: `{"type":"Feature","geometry":null}`}, "not a geometry type"},
		{"geojson no coordinates", Geometry{Format: "geojson", CRS: "EPSG:4326", Data: `{"type":"LineString"}`}, "needs coordinates"},
		{"too big", Geometry{Format: "wkt", CRS: "local:a", Data: "POINT (" + strings.Repeat("1", MaxGeometryBytes) + ")"}, "over the"},
	}
	for _, c := range cases {
		err := c.g.Validate()
		if c.want == "" {
			if err != nil {
				t.Errorf("%s: refused: %v", c.name, err)
			}
			continue
		}
		if !errors.Is(err, ErrInvalidGeometry) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want a refusal naming %q", c.name, err, c.want)
		}
	}
}

// Two spellings of one value give one canonical text; GeoJSON data may come
// as an object or as its text; unknown fields are refused.
func TestGeometry_CanonicalText(t *testing.T) {
	a, err := CanonicalGeometry(`{"format":"geojson","crs":"EPSG:4326","data":{"type": "Point", "coordinates": [1, 2]}}`)
	if err != nil {
		t.Fatal(err)
	}
	b, err := CanonicalGeometry(`{"format":"geojson","crs":"EPSG:4326","data":"{\"type\":\"Point\",\"coordinates\":[1,2]}"}`)
	if err != nil || a != b {
		t.Fatalf("canonical texts differ: %q vs %q (%v)", a, b, err)
	}
	g, err := ParseGeometry(a)
	if err != nil || g.Data != `{"type":"Point","coordinates":[1,2]}` {
		t.Fatalf("round trip: %+v %v", g, err)
	}
	if _, err := CanonicalGeometry(`{"format":"wkt","crs":"local:a","data":"POINT (1 2)","srid":4326}`); !errors.Is(err, ErrInvalidGeometry) {
		t.Fatalf("an unknown field: %v", err)
	}
}

// A kind declares a geometry property; a value that is not a valid geometry
// is refused as a kind refusal, a valid one passes.
func TestGeometry_KindDeclaresAndValidates(t *testing.T) {
	reg, err := NewKindRegistry([]KindSpec{{Kind: "stop", Predicates: map[string]ValueSpec{"location": {Type: ValueTypeGeometry}}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ok := StatementValue{Predicate: "location", Type: ValueTypeGeometry, Geometry: `{"format":"wkt","crs":"local:yard","data":"POINT (3 4)"}`}
	if err := reg.ValidateValues("stop", []StatementValue{ok}); err != nil {
		t.Fatal(err)
	}
	bad := ok
	bad.Geometry = `{"format":"geojson","crs":"EPSG:3857","data":{"type":"Point","coordinates":[1,2]}}`
	if err := reg.ValidateValues("stop", []StatementValue{bad}); !errors.Is(err, ErrKindRefused) {
		t.Fatalf("GeoJSON outside WGS84: %v", err)
	}
}
