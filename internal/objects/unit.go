package objects

import "github.com/cambrian-sh/core/domain"

// Units on object reads (ADR-0161 D2; ENG-2411). A typed row carries the unit
// of its stored value (observations.unit): the property's declared storage
// unit after the mapping converted the value, or the source's unit for a
// count-like property that declares no storage unit (packaging is converted
// at read, never at ingest, D2 [F12]). The object page shows the winning
// row's unit; where the row states none (rows written before the unit column,
// object rows not rewritten since) the declared storage unit stands in.

// unitOr is u, else the declared storage unit of property name ("" when the
// kind declares none).
func unitOr(u string, spec domain.KindSpec, name string) string {
	if u != "" {
		return u
	}
	if vs, ok := spec.Predicates[name]; ok && vs.Quantity != nil {
		return vs.Quantity.Unit
	}
	return ""
}

// fillDeclaredUnits gives every shown value without a stored unit its
// property's declared one.
func fillDeclaredUnits(spec domain.KindSpec, view *domain.ObjectView) {
	for i := range view.Properties {
		view.Properties[i].Unit = unitOr(view.Properties[i].Unit, spec, view.Properties[i].Property)
	}
}
