package records

import (
	"context"
	"slices"
	"testing"

	"github.com/cambrian-sh/core/domain"
)

// ENG-2651: company_records reports the connected source of every row it hands
// back through the call's content-source report; a row without one is unnamed.

const erp = "ingress:odoo-sale-order"

func sourcedPlane() *fakePlane {
	p := orderPlane()
	p.entities[0].Sources = []string{erp}
	for k, r := range p.points {
		r["logical_source"] = erp
		p.points[k] = r
	}
	for _, r := range p.events {
		r["logical_source"] = erp
	}
	return p
}

func reported(t *testing.T, kt domain.KernelTool, args string) domain.Consumption {
	t.Helper()
	ctx, rep := domain.WithContentSourceReport(domain.WithScope(context.Background(), rep))
	if _, err := call(t, kt, ctx, args); err != nil {
		t.Fatal(err)
	}
	return rep.Consumption(domain.SourceIngested, nil)
}

func TestSources_GetFindAndEventsNameEachRowsSource(t *testing.T) {
	kt := mustNew(t, Deps{Plane: sourcedPlane()})
	for _, args := range []string{
		`{"action":"get","id":"ORD-1042"}`,
		`{"action":"find","id":"ORD"}`,
		`{"action":"events","id":"ORD-1042"}`,
	} {
		c := reported(t, kt, args)
		if c.Unnamed || !slices.Equal(c.Sources, []string{erp}) {
			t.Errorf("%s: reported %+v, want only %s", args, c, erp)
		}
	}
}

func TestSources_ARowWithoutASourceIsUnnamed(t *testing.T) {
	p := sourcedPlane()
	delete(p.events[1], "logical_source")
	kt := mustNew(t, Deps{Plane: p})
	c := reported(t, kt, `{"action":"events","id":"ORD-1042"}`)
	if !c.Unnamed || !slices.Equal(c.Sources, []string{erp}) {
		t.Fatalf("reported %+v, want %s and unnamed", c, erp)
	}
	p.entities[0].UnnamedSource = true
	if c := reported(t, kt, `{"action":"find","id":"ORD"}`); !c.Unnamed {
		t.Fatalf("find of an entity with an unsourced row reported %+v", c)
	}
}

func TestSources_ObjectsAreReportedThroughTheirEntitysRows(t *testing.T) {
	p := sourcedPlane()
	p.entities = append(p.entities, domain.CatalogEntity{ID: "DEV-7", Sources: []string{"ingress:odoo-quality-alert"}})
	objs := &fakeObjects{view: &domain.ObjectView{EntityID: "ORD-1042", Kind: "order",
		Properties: []domain.ObjectProperty{{Property: "carrier", Value: domain.StatementValue{Type: "text", Text: "DHL"}}}}}
	kt := mustNew(t, Deps{Plane: p, Objects: objs})
	c := reported(t, kt, `{"action":"find","kind":"deviation"}`)
	if c.Unnamed || !slices.Equal(c.Sources, []string{"ingress:odoo-quality-alert"}) {
		t.Fatalf("objects list reported %+v", c)
	}
	last := p.filters[len(p.filters)-1]
	if !last.IncludeResolutions || !slices.Equal(last.IDs, []string{"DEV-7"}) {
		t.Fatalf("object sources not read through the catalog with resolutions: %+v", last)
	}
	if c := reported(t, kt, `{"action":"get","id":"ORD-1042"}`); c.Unnamed || !slices.Equal(c.Sources, []string{erp}) {
		t.Fatalf("get with object reported %+v", c)
	}
	// An object the catalog does not list (no readable row behind it) is unknown.
	p.entities = p.entities[:1]
	if c := reported(t, kt, `{"action":"find","kind":"deviation"}`); !c.Unnamed {
		t.Fatalf("unlisted object reported %+v", c)
	}
}

func TestSources_TypesIsUnnamedAndARefusalCarriesNothing(t *testing.T) {
	kt := mustNew(t, Deps{Plane: sourcedPlane()})
	if c := reported(t, kt, `{"action":"types"}`); !c.Unnamed {
		t.Fatalf("types reported %+v, want unnamed", c)
	}
	ctx, r := domain.WithContentSourceReport(domain.WithScope(context.Background(), rep))
	if _, err := call(t, kt, ctx, `{"action":"nope"}`); err == nil {
		t.Fatal("bad action accepted")
	}
	if c := r.Consumption(domain.SourceIngested, nil); c.Unnamed || len(c.Sources) != 0 {
		t.Fatalf("refusal reported %+v, want nothing", c)
	}
}

func TestSources_AsOfReadIsReportedBySourceAndEntityRows(t *testing.T) {
	p := sourcedPlane()
	p.entities = append(p.entities, domain.CatalogEntity{ID: "sale_order/1", Sources: []string{erp}})
	objs := pastOrder()
	objs.past.Properties[0].Source = erp
	kt := mustNew(t, Deps{Plane: p, Objects: objs})
	if c := reported(t, kt, `{"action":"get","id":"sale_order/1","as_of":"2026-11-21"}`); c.Unnamed || !slices.Equal(c.Sources, []string{erp}) {
		t.Fatalf("as-of read reported %+v", c)
	}
	objs.past.Properties[0].Source = ""
	if c := reported(t, kt, `{"action":"get","id":"sale_order/1","as_of":"2026-11-21"}`); !c.Unnamed {
		t.Fatalf("an as-of value with no source must be unnamed: %+v", c)
	}
}
