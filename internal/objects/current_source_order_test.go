package objects

import (
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// ENG-2666: two changes a source logged in the same second are ordered by the
// source's own change id, never by the order Cambrian inserted them.

func withOrder(c Candidate, rev string) Candidate {
	c.SourceOrder = SourceOrderOf(rev)
	return c
}

func TestCurrent_SameSecondChangesOfOneSourceFollowTheChangeID(t *testing.T) {
	s := spec(false, map[string]domain.ValueSpec{"promised": {Type: "text"}})
	st := Current(s, []Candidate{
		withOrder(cand("promised", text("promised", "jan-25"), 0, "odoo", "o3"), "101"),
		// Inserted first (lower id) but logged later: change 103 beats 102.
		withOrder(cand("promised", text("promised", "feb-01"), time.Second, "odoo", "o4"), "103"),
		withOrder(cand("promised", text("promised", "jan-28"), time.Second, "odoo", "o9"), "102"),
	})
	if got := st.Props["promised"]; got.Value.Text != "feb-01" {
		t.Fatalf("same-second changes: want change 103 (feb-01), got %+v", got)
	}
}

func TestCurrent_ChangeIDsCompareAsNumbers(t *testing.T) {
	s := spec(false, map[string]domain.ValueSpec{"promised": {Type: "text"}})
	st := Current(s, []Candidate{
		withOrder(cand("promised", text("promised", "later"), 0, "odoo", "o1"), "10"),
		withOrder(cand("promised", text("promised", "earlier"), 0, "odoo", "o2"), "9"),
	})
	if got := st.Props["promised"]; got.Value.Text != "later" {
		t.Fatalf("change 10 is after change 9 (not lexical), got %+v", got)
	}
}

func TestCurrent_RecordReadAtTheSameTimeBeatsLoggedChanges(t *testing.T) {
	s := spec(false, map[string]domain.ValueSpec{"promised": {Type: "text"}})
	st := Current(s, []Candidate{
		withOrder(cand("promised", text("promised", "record"), 0, "odoo", "o1"), ""),
		withOrder(cand("promised", text("promised", "logged"), 0, "odoo", "o2"), "500"),
	})
	if got := st.Props["promised"]; got.Value.Text != "record" {
		t.Fatalf("a record read shows the record after its same-time changes, got %+v", got)
	}
}

func TestCurrent_SourceOrderDoesNotRankAcrossSources(t *testing.T) {
	s := spec(false, map[string]domain.ValueSpec{"promised": {Type: "text"}})
	st := Current(s, []Candidate{
		withOrder(cand("promised", text("promised", "a"), 0, "odoo", "o1"), "900"),
		withOrder(cand("promised", text("promised", "b"), 0, "crm", "o2"), "1"),
	})
	if got := st.Props["promised"]; got.Value.Text != "b" || !got.Conflict {
		t.Fatalf("across sources the id still decides at equal time, got %+v", got)
	}
}

func TestSourceOrderOf(t *testing.T) {
	for in, want := range map[string]string{
		"": "", "0": "0", "000": "0", "0042": "42", "123": "123", "12a": "", "-1": "", "1.5": "",
		"sha256:abc": "", "123456789012345678901234567890123456789": "", // 39 digits: not a number here
	} {
		if got := SourceOrderOf(in); got != want {
			t.Errorf("SourceOrderOf(%q) = %q, want %q", in, got, want)
		}
	}
	if !sourceOrderLess("9", "10") || sourceOrderLess("10", "9") || !sourceOrderLess("10", "") || sourceOrderLess("", "10") || sourceOrderLess("", "") {
		t.Error("sourceOrderLess: numbers by value, no number is the latest")
	}
}
