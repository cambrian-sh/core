package asofpg_test

import (
	"reflect"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// ENG-2703: an as-of list reads only the candidates of the properties it uses
// (fields, conditions, sort, groups, metrics). Through the real event store
// and reader, its answer must equal the answer of a list over every property:
// the same objects (an object that exists at T only through a property the
// list does not name is still listed) and the same values.
func TestPg_ENG2703_NarrowedAsOfListEqualsTheFullList(t *testing.T) {
	// Not parallel: a scratch schema's migration beside the parallel as-of
	// tests deadlocked them (asof_known_pg_test.go).
	w := newKnownWorld(t, "ao-narrow")
	o1, o2, o3 := aoOrder+"/O-1", aoOrder+"/O-2", aoOrder+"/O-3"
	ents := []string{o1, o2, o3}

	list := func(at time.Time, view string, q domain.ObjectsQuery) domain.ObjectsResult {
		t.Helper()
		q.Namespace, q.Kind = w.ns, aoOrder
		q.AsOf = &domain.ObjectAsOf{At: at, View: view, Entities: ents}
		res, err := w.e.reader.List(w.e.ctx, aoReader, q)
		if err != nil {
			t.Fatalf("%s @%s %+v: %v", view, at, q, err)
		}
		return res
	}
	// valuesOf renders each row's values of the named properties.
	valuesOf := func(res domain.ObjectsResult, names ...string) map[string]map[string]string {
		out := map[string]map[string]string{}
		for _, r := range res.Rows {
			m := map[string]string{}
			for _, v := range r.Values {
				for _, n := range names {
					if v.Property == n {
						m[n] = renderValue(v.Value)
					}
				}
			}
			out[r.EntityID] = m
		}
		return out
	}

	// Known view after L2: the entities were minted at write time (after T),
	// so O-2 exists at T only through its counted qty. A list of status alone
	// reads no qty candidate and must still list O-2, with no value.
	at := w.l2.Add(time.Minute)
	full := list(at, domain.ObjectViewKnown, domain.ObjectsQuery{})
	narrow := list(at, domain.ObjectViewKnown, domain.ObjectsQuery{Fields: []string{"status"}})
	if got, want := valuesOf(narrow, "status"), valuesOf(full, "status"); !reflect.DeepEqual(got, want) {
		t.Errorf("known @L2+1m: list of status %v, full list %v", got, want)
	}
	if v, ok := valuesOf(narrow, "status")[o2]; !ok || len(v) != 0 {
		t.Errorf("known @L2+1m: O-2 (exists through qty only) = %v, listed %v; want listed with no status", v, ok)
	}

	// Every view at the boundary, with a condition and a sort on one property
	// and a field of another.
	now := w.e.boundary()
	for _, view := range []string{domain.ObjectViewObserved, domain.ObjectViewReconstructed, domain.ObjectViewKnown} {
		full := list(now, view, domain.ObjectsQuery{OrderBy: []domain.ObjectOrder{{Property: "qty", Desc: true}}})
		narrow := list(now, view, domain.ObjectsQuery{Fields: []string{"status"},
			OrderBy: []domain.ObjectOrder{{Property: "qty", Desc: true}}})
		var fullIDs, narrowIDs []string
		for _, r := range full.Rows {
			fullIDs = append(fullIDs, r.EntityID)
		}
		for _, r := range narrow.Rows {
			narrowIDs = append(narrowIDs, r.EntityID)
		}
		if !reflect.DeepEqual(narrowIDs, fullIDs) || len(fullIDs) != 3 {
			t.Errorf("%s now: sorted by qty, list of status %v, full list %v (want all three)", view, narrowIDs, fullIDs)
		}
		if got, want := valuesOf(narrow, "status"), valuesOf(full, "status"); !reflect.DeepEqual(got, want) {
			t.Errorf("%s now: status %v, full list %v", view, got, want)
		}
		cond := []domain.ObjectCondition{{Property: "qty", Op: domain.ObjectOpGe, Values: []domain.StatementValue{num(5)}}}
		fullC := list(now, view, domain.ObjectsQuery{Where: cond})
		narrowC := list(now, view, domain.ObjectsQuery{Fields: []string{"qty"}, Where: cond})
		if got, want := valuesOf(narrowC, "qty"), valuesOf(fullC, "qty"); !reflect.DeepEqual(got, want) || len(got) != 2 {
			t.Errorf("%s now: qty >= 5, list of qty %v, full list %v (want O-2 and O-3)", view, got, want)
		}
	}
}
