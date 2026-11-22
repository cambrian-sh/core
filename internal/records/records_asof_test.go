package records

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// ENG-2672: a past-date question reads history through get with as_of; a get
// without it says its values are today's.

func (o *fakeObjects) GetAsOf(_ context.Context, scope *domain.TagPredicate, _, id string, a domain.ObjectAsOf) (domain.ObjectView, error) {
	o.scopes = append(o.scopes, scope)
	o.asOf = append(o.asOf, a)
	if o.past == nil || o.past.EntityID != id || (!o.pastFrom.IsZero() && a.At.Before(o.pastFrom)) {
		return domain.ObjectView{}, domain.ErrObjectNotFound
	}
	return *o.past, nil
}

func pastOrder() *fakeObjects {
	changed := time.Date(2026, 11, 20, 15, 7, 59, 0, time.UTC)
	return &fakeObjects{pastFrom: changed, past: &domain.ObjectView{EntityID: "sale_order/1", Kind: "sale_order",
		Properties: []domain.ObjectProperty{{Property: "commitment_date",
			Value: domain.StatementValue{Type: "date", Date: time.Date(2026, 2, 1, 17, 15, 0, 0, time.UTC)},
			At:    changed, KnownAt: &changed}},
		Timeline: []domain.ObjectTimelineEntry{{Kind: "change", At: changed, Property: "commitment_date",
			Value: domain.StatementValue{Type: "date", Date: time.Date(2026, 2, 1, 17, 15, 0, 0, time.UTC)}}}}}
}

func TestGetAsOf_ADateReadsTheEndOfThatDayInTheKnownView(t *testing.T) {
	objs := pastOrder()
	kt := mustNew(t, Deps{Plane: orderPlane(), Objects: objs})
	m, err := call(t, kt, domain.WithScope(context.Background(), rep), `{"action":"get","id":"sale_order/1","as_of":"2026-11-21"}`)
	if err != nil {
		t.Fatal(err)
	}
	if len(objs.asOf) != 1 {
		t.Fatalf("as-of reads = %d, want 1", len(objs.asOf))
	}
	want := time.Date(2026, 11, 21, 23, 59, 59, 999999000, time.UTC)
	if a := objs.asOf[0]; !a.At.Equal(want) || a.View != domain.ObjectViewKnown {
		t.Fatalf("as-of read = %+v, want the end of 21 Nov in the known view", a)
	}
	if objs.scopes[0] != rep {
		t.Fatal("the as-of read must run under the caller's predicate")
	}
	body, _ := json.Marshal(m)
	for _, w := range []string{`"found":true`, `"value":"2026-02-01T17:15:00Z"`, `"view":"known"`, `"at":"2026-11-21T23:59:59.999999Z"`, `"history"`} {
		if !strings.Contains(string(body), w) {
			t.Errorf("answer lacks %s: %s", w, body)
		}
	}
}

func TestGetAsOf_NamedViewAndExactTime(t *testing.T) {
	objs := pastOrder()
	kt := mustNew(t, Deps{Plane: orderPlane(), Objects: objs})
	if _, err := call(t, kt, domain.WithScope(context.Background(), rep),
		`{"action":"get","id":"sale_order/1","as_of":"2026-11-21T09:00:00+03:00","view":"observed"}`); err != nil {
		t.Fatal(err)
	}
	if a := objs.asOf[0]; !a.At.Equal(time.Date(2026, 11, 21, 6, 0, 0, 0, time.UTC)) || a.View != domain.ObjectViewObserved {
		t.Fatalf("as-of read = %+v, want 06:00Z observed", a)
	}
}

func TestGetAsOf_BeforeTheRecordExistedIsNotTodaysValue(t *testing.T) {
	objs := pastOrder()
	kt := mustNew(t, Deps{Plane: orderPlane(), Objects: objs})
	m, err := call(t, kt, domain.WithScope(context.Background(), rep), `{"action":"get","id":"sale_order/1","as_of":"2026-11-19"}`)
	if err != nil {
		t.Fatal(err)
	}
	if m["found"] != false || !strings.Contains(m["note"].(string), "Do not substitute today's value") {
		t.Fatalf("before the record was known: %v", m)
	}
	if _, ok := m["record"]; ok {
		t.Fatalf("no record may be returned: %v", m)
	}
}

func TestGetAsOf_Refusals(t *testing.T) {
	ctx := domain.WithScope(context.Background(), rep)
	kt := mustNew(t, Deps{Plane: orderPlane(), Objects: pastOrder()})
	for args, want := range map[string]string{
		`{"action":"get","id":"sale_order/1","as_of":"21 Nov"}`:                    "as_of must be RFC3339",
		`{"action":"get","id":"sale_order/1","as_of":"2999-01-01"}`:                "in the future",
		`{"action":"get","id":"sale_order/1","as_of":"2026-11-21","view":"later"}`: "view must be known, observed or reconstructed",
		`{"action":"get","id":"sale_order/1","view":"known"}`:                      "view applies to get with as_of only",
	} {
		if _, err := call(t, kt, ctx, args); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", args, err, want)
		}
	}
	noObjects := mustNew(t, Deps{Plane: orderPlane()})
	if _, err := call(t, noObjects, ctx, `{"action":"get","id":"ORD-1042","as_of":"2026-11-21"}`); err == nil ||
		!strings.Contains(err.Error(), "only the current value") {
		t.Errorf("no objects reader: err = %v, want the current-value-only refusal", err)
	}
}

func TestGet_WithoutAsOfSaysTheValuesAreTodays(t *testing.T) {
	kt := mustNew(t, Deps{Plane: orderPlane(), Objects: &fakeObjects{}})
	m, err := call(t, kt, domain.WithScope(context.Background(), rep), `{"action":"get","id":"ORD-1042"}`)
	if err != nil {
		t.Fatal(err)
	}
	if s, _ := m["values_as_of"].(string); !strings.HasPrefix(s, "today") {
		t.Fatalf("values_as_of = %q, want it to say the values are today's", s)
	}
	body, _ := json.Marshal(m)
	if strings.Contains(string(body), `"as_of"`) {
		t.Fatalf("a current answer must not carry an as_of label on its values: %s", body)
	}
}

func TestSpec_TellsTheModelToUseAsOfForPastDates(t *testing.T) {
	sp := mustNew(t, Deps{Plane: orderPlane()}).Spec()
	if !strings.Contains(sp.Description, "PAST DATES") || !strings.Contains(string(sp.Schema), `"as_of"`) || !strings.Contains(string(sp.Schema), `"view"`) {
		t.Fatal("the menu entry must offer as_of and view and say when to use them")
	}
}

func TestParseAsOf_TodaysDateMeansNow(t *testing.T) {
	now := time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)
	at, err := parseAsOf("2026-11-22", now)
	if err != nil || !at.Equal(now) {
		t.Fatalf("today's date = %v, %v; want now", at, err)
	}
}
