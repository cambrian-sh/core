package postgres

import (
	"reflect"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// CAMBR-DF94 on the store (migration 0098): the egress refusals of a call are
// stored with its run-ledger entry and read back by Get and Find; an entry
// with none reads back with none.
func TestPg_LedgerEntryKeepsItsEgressRefusals(t *testing.T) {
	st, _, ctx := newLedgerStore(t)
	at := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	e := pgEntry("led_pgled_egress", domain.LedgerToolResult, "pgled-egress-run", "pgled-egress-turn", -1, "", `{"status":403}`, time.Now().Add(time.Hour))
	e.EgressRefused = []domain.LedgerEgressRefusal{{Server: "fetcher", Target: "other.example.net:443", Reason: "not in the declared allowlist", At: at}}
	if err := st.Put(ctx, e); err != nil {
		t.Fatal(err)
	}
	plain := pgEntry("led_pgled_egress_none", domain.LedgerToolResult, "pgled-egress-run", "pgled-egress-turn", -1, "", `{"status":200}`, time.Now().Add(time.Hour))
	if err := st.Put(ctx, plain); err != nil {
		t.Fatal(err)
	}
	got, err := st.Get(ctx, e.ID)
	if err != nil || got == nil {
		t.Fatalf("get: %v %v", got, err)
	}
	if !reflect.DeepEqual(got.EgressRefused, e.EgressRefused) {
		t.Fatalf("egress refusals = %+v, want %+v", got.EgressRefused, e.EgressRefused)
	}
	rows, err := st.Find(ctx, domain.LedgerQuery{RunID: "pgled-egress-run"})
	if err != nil || len(rows) != 2 {
		t.Fatalf("find: %d rows, %v", len(rows), err)
	}
	for _, r := range rows {
		switch r.ID {
		case e.ID:
			if !reflect.DeepEqual(r.EgressRefused, e.EgressRefused) {
				t.Fatalf("find: egress refusals = %+v", r.EgressRefused)
			}
		case plain.ID:
			if r.EgressRefused != nil {
				t.Fatalf("an entry with no refusal reads back with %+v", r.EgressRefused)
			}
		}
	}
}
