package domain

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// The geometry value type (ADR-0175 D7, amending ADR-0161 value types).
//
// A geometry value is a shape — a stop location, a route shape, a pipe
// layout — in one format and one reference system, both required:
//
//   - format "geojson": RFC 7946 GeoJSON geometry, only in WGS84
//     (reference system EPSG:4326, as the RFC requires);
//   - format "wkt": Well-Known Text in any other EPSG system ("EPSG:<code>")
//     or a declared local frame ("local:<frame>"), such as a schematic or a
//     building.
//
// Core checks the format, the reference system and the size only. Validity,
// projection and spatial operations run in the sandbox (Shapely, pyproj,
// GeoPandas); core has no spatial index and no spatial predicates. A value
// stays in its source frame: engineering frames and schematics have no
// meaningful latitude and longitude, and conversion loses precision.
//
// StatementValue.Geometry carries the value's canonical JSON text
// (CanonicalGeometry), exactly as Decimal carries a decimal's canonical text:
// a comparable string, stored in the value_text column under value_type
// "geometry" (no new column: core never computes on it).

// ValueTypeGeometry is the declared and statement value type of a geometry.
const ValueTypeGeometry = "geometry"

// Geometry formats.
const (
	GeometryFormatGeoJSON = "geojson"
	GeometryFormatWKT     = "wkt"
)

// GeometryCRSWGS84 is the only reference system a GeoJSON value may carry.
const GeometryCRSWGS84 = "EPSG:4326"

// MaxGeometryBytes bounds a geometry value's data. A shape beyond it is a
// dataset, not a value: it belongs in the ledger as evidence (a native file),
// and the sandbox reads it from there.
const MaxGeometryBytes = 1 << 20

// ErrInvalidGeometry marks a geometry value core refuses: no or an unknown
// format, no or a malformed reference system, a GeoJSON value outside WGS84,
// data that is not of its format, or data over MaxGeometryBytes.
var ErrInvalidGeometry = errors.New("invalid geometry value")

// Geometry is one geometry value: its format, its reference system and its
// data (GeoJSON geometry JSON or WKT text).
type Geometry struct {
	Format string `json:"format"`
	CRS    string `json:"crs"`
	Data   string `json:"data"`
}

var (
	epsgCRS  = regexp.MustCompile(`^EPSG:[1-9][0-9]{0,8}$`)
	localCRS = regexp.MustCompile(`^local:[a-z0-9][a-z0-9_.-]{0,127}$`)
	// wktTag is a WKT geometry's leading tag with an optional Z, M or ZM.
	wktTag = regexp.MustCompile(`(?i)^(POINT|LINESTRING|POLYGON|MULTIPOINT|MULTILINESTRING|MULTIPOLYGON|GEOMETRYCOLLECTION|TRIANGLE|TIN|POLYHEDRALSURFACE|CIRCULARSTRING|COMPOUNDCURVE|CURVEPOLYGON|MULTICURVE|MULTISURFACE)(\s+(Z|M|ZM))?\s*(\(|EMPTY\b)`)
)

// geoJSONTypes are the RFC 7946 geometry object types.
var geoJSONTypes = map[string]bool{"Point": true, "MultiPoint": true, "LineString": true, "MultiLineString": true,
	"Polygon": true, "MultiPolygon": true, "GeometryCollection": true}

// Validate checks the format, the reference system and the size; it does not
// check that the shape is valid (that is a sandbox method's work).
func (g Geometry) Validate() error {
	if len(g.Data) == 0 {
		return fmt.Errorf("%w: no data", ErrInvalidGeometry)
	}
	if len(g.Data) > MaxGeometryBytes {
		return fmt.Errorf("%w: %d bytes of data, over the %d a value may carry; keep the shape as evidence", ErrInvalidGeometry, len(g.Data), MaxGeometryBytes)
	}
	switch g.Format {
	case GeometryFormatGeoJSON:
		if g.CRS != GeometryCRSWGS84 {
			return fmt.Errorf("%w: GeoJSON is only in WGS84 (%s, RFC 7946), not %q; use WKT for another reference system", ErrInvalidGeometry, GeometryCRSWGS84, g.CRS)
		}
		var obj struct {
			Type        string            `json:"type"`
			Coordinates json.RawMessage   `json:"coordinates"`
			Geometries  []json.RawMessage `json:"geometries"`
		}
		if err := json.Unmarshal([]byte(g.Data), &obj); err != nil {
			return fmt.Errorf("%w: GeoJSON data is not a JSON object: %v", ErrInvalidGeometry, err)
		}
		if !geoJSONTypes[obj.Type] {
			return fmt.Errorf("%w: GeoJSON type %q is not a geometry type", ErrInvalidGeometry, obj.Type)
		}
		if obj.Type == "GeometryCollection" {
			if obj.Geometries == nil {
				return fmt.Errorf("%w: a GeometryCollection needs geometries", ErrInvalidGeometry)
			}
		} else if len(obj.Coordinates) == 0 || bytes.Equal(obj.Coordinates, []byte("null")) {
			return fmt.Errorf("%w: a %s needs coordinates", ErrInvalidGeometry, obj.Type)
		}
	case GeometryFormatWKT:
		switch {
		case g.CRS == "":
			return fmt.Errorf("%w: a reference system is required (EPSG:<code> or local:<frame>)", ErrInvalidGeometry)
		case g.CRS == GeometryCRSWGS84:
			return fmt.Errorf("%w: a WGS84 shape is GeoJSON (RFC 7946); WKT is for another reference system", ErrInvalidGeometry)
		case !epsgCRS.MatchString(g.CRS) && !localCRS.MatchString(g.CRS):
			return fmt.Errorf("%w: reference system %q is neither EPSG:<code> nor local:<frame>", ErrInvalidGeometry, g.CRS)
		}
		if !wktTag.MatchString(strings.TrimSpace(g.Data)) {
			return fmt.Errorf("%w: data is not WKT", ErrInvalidGeometry)
		}
	case "":
		return fmt.Errorf("%w: a format is required (geojson or wkt)", ErrInvalidGeometry)
	default:
		return fmt.Errorf("%w: unknown format %q (geojson or wkt)", ErrInvalidGeometry, g.Format)
	}
	if g.CRS == "" {
		return fmt.Errorf("%w: a reference system is required", ErrInvalidGeometry)
	}
	return nil
}

// Canonical is the value's canonical JSON text: validated, the GeoJSON data
// compacted, WKT data trimmed. Two spellings of one value give one text.
func (g Geometry) Canonical() (string, error) {
	if err := g.Validate(); err != nil {
		return "", err
	}
	c := g
	if g.Format == GeometryFormatGeoJSON {
		var buf bytes.Buffer
		if err := json.Compact(&buf, []byte(g.Data)); err != nil {
			return "", fmt.Errorf("%w: %v", ErrInvalidGeometry, err)
		}
		c.Data = buf.String()
	} else {
		c.Data = strings.TrimSpace(g.Data)
	}
	b, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// ParseGeometry reads a geometry value's JSON text ({"format","crs","data"})
// and validates it. GeoJSON data may be given as a JSON object or as its
// text.
func ParseGeometry(s string) (Geometry, error) {
	var raw struct {
		Format string          `json:"format"`
		CRS    string          `json:"crs"`
		Data   json.RawMessage `json:"data"`
	}
	dec := json.NewDecoder(strings.NewReader(s))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&raw); err != nil {
		return Geometry{}, fmt.Errorf("%w: not a geometry value (format, crs, data): %v", ErrInvalidGeometry, err)
	}
	g := Geometry{Format: raw.Format, CRS: raw.CRS}
	var text string
	if err := json.Unmarshal(raw.Data, &text); err == nil {
		g.Data = text
	} else {
		g.Data = string(raw.Data)
	}
	return g, g.Validate()
}

// CanonicalGeometry parses a geometry value's JSON text and returns its
// canonical text.
func CanonicalGeometry(s string) (string, error) {
	g, err := ParseGeometry(s)
	if err != nil {
		return "", err
	}
	return g.Canonical()
}
