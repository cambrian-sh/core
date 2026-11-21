package objects

import (
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/cambrian-sh/core/domain"
)

func clear(pred string, at time.Duration, src, id string) Candidate {
	return cand(pred, domain.ClearedValue(pred), at, src, id)
}

// U15 (ADR-0161 D6, ENG-2424): a cleared winner is no value; a later value of
// the same source wins over the clear; one source's clear does not remove
// another source's value; when every source cleared, State.Cleared states
// the winning clear ("cleared at T (source S)").
func TestA1_U15_ClearedRowsInCurrent(t *testing.T) {
	s := spec(false, map[string]domain.ValueSpec{"email": {Type: "text"}, "temp": {Type: "number", Temporal: domain.TemporalSeries}})

	st := Current(s, []Candidate{
		cand("email", text("email", "a@x"), time.Hour, "erp", "o1"),
		clear("email", 2*time.Hour, "erp", "o2"),
	})
	if _, ok := st.Props["email"]; ok {
		t.Fatalf("a cleared winner is no value: %+v", st.Props["email"])
	}
	if c, ok := st.Cleared["email"]; !ok || c.Source != "erp" || !c.At.Equal(t0.Add(2*time.Hour)) {
		t.Fatalf("cleared at T (source S): %+v", st.Cleared)
	}

	st = Current(s, []Candidate{
		cand("email", text("email", "a@x"), time.Hour, "erp", "o1"),
		clear("email", 2*time.Hour, "erp", "o2"),
		cand("email", text("email", "b@x"), 3*time.Hour, "erp", "o3"),
	})
	if st.Props["email"].Value.Text != "b@x" || len(st.Cleared) != 0 {
		t.Fatalf("a later value of the same source wins over the clear: %+v %+v", st.Props, st.Cleared)
	}

	// A clear that happened BEFORE the value it arrived after loses to it.
	st = Current(s, []Candidate{
		cand("email", text("email", "a@x"), 2*time.Hour, "erp", "o1"),
		clear("email", time.Hour, "erp", "o2"),
	})
	if st.Props["email"].Value.Text != "a@x" {
		t.Fatalf("an earlier clear loses by event time: %+v", st.Props)
	}

	// One source's clear does not remove another source's value — even one
	// that is older and ranks lower.
	s2 := spec(false, map[string]domain.ValueSpec{"email": {Type: "text", Authority: []string{"erp", "crm"}}})
	st = Current(s2, []Candidate{
		cand("email", text("email", "erp@x"), time.Hour, "erp", "o1"),
		clear("email", 3*time.Hour, "erp", "o3"),
		cand("email", text("email", "crm@x"), 2*time.Hour, "crm", "o2"),
	})
	got := st.Props["email"]
	if got.Value.Text != "crm@x" || got.Source != "crm" || got.Conflict {
		t.Fatalf("the other source's value stands, with no conflict against a cleared source: %+v", got)
	}
	if len(BestBySource([]Candidate{
		cand("email", text("email", "erp@x"), time.Hour, "erp", "o1"),
		clear("email", 3*time.Hour, "erp", "o3"),
	}, nil)) != 0 {
		t.Fatal("a source whose best row is a clear offers no alternative value")
	}

	// Freshness: a cleared property has no value to judge, so never stale.
	sf := spec(false, map[string]domain.ValueSpec{"email": {Type: "text", Freshness: "1h"}})
	stf := Current(sf, []Candidate{cand("email", text("email", "a@x"), 0, "erp", "o1"), clear("email", time.Minute, "erp", "o2")})
	Freshen(sf, &stf, t0.Add(48*time.Hour))
	if len(stf.Props) != 0 {
		t.Fatalf("no value, nothing stale: %+v", stf.Props)
	}
}

// R4, the pure half (ADR-0161 D6): for random set / clear / re-set histories
// over several sources, Current equals a brute-force replay in which a clear
// means "no value from that source from then on".
func TestA1_R4_ClearedReplay(t *testing.T) {
	s := spec(false, map[string]domain.ValueSpec{"email": {Type: "text"}})
	rapid.Check(t, func(rt *rapid.T) {
		n := rapid.IntRange(1, 12).Draw(rt, "n")
		var cs []Candidate
		for i := 0; i < n; i++ {
			src := rapid.SampledFrom([]string{"erp", "crm", "web"}).Draw(rt, "src")
			at := time.Duration(rapid.IntRange(0, 20).Draw(rt, "at")) * time.Minute
			id := "o" + string(rune('a'+i))
			if rapid.Bool().Draw(rt, "clear") {
				cs = append(cs, clear("email", at, src, id))
			} else {
				cs = append(cs, cand("email", text("email", rapid.SampledFrom([]string{"a", "b"}).Draw(rt, "v")), at, src, id))
			}
		}
		// Brute force: each source's latest row by (time, id); a source whose
		// latest row is a clear has no value; the winner is the latest value
		// among the rest; none left and some source cleared → cleared.
		latest := map[string]Candidate{}
		for _, c := range cs {
			if l, ok := latest[c.Source]; !ok || c.At.After(l.At) || (c.At.Equal(l.At) && c.ID > l.ID) {
				latest[c.Source] = c
			}
		}
		var want *Candidate
		anyClear := false
		for _, c := range latest {
			if c.Value.Type == domain.ValueTypeCleared {
				anyClear = true
				continue
			}
			if want == nil || c.At.After(want.At) || (c.At.Equal(want.At) && c.ID > want.ID) {
				cc := c
				want = &cc
			}
		}
		st := Current(s, cs)
		got, ok := st.Props["email"]
		switch {
		case want == nil:
			if ok {
				rt.Fatalf("no source holds a value, got %+v", got)
			}
			if _, cl := st.Cleared["email"]; cl != anyClear {
				rt.Fatalf("cleared marker %v, want %v", cl, anyClear)
			}
		case !ok || got.ID != want.ID:
			rt.Fatalf("winner %+v, want %+v", got, *want)
		}
	})
}
