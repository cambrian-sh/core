package postgres

import (
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// ADR-0180 D6: ExpireDatasetEntries ends only dataset-kind entries' retention;
// an expired part reads as absent at once and the purge deletes it.
func TestPg_LedgerExpireDatasetEntriesTouchesOnlyDatasetKinds(t *testing.T) {
	st, _, ctx := newLedgerStore(t)
	later := time.Now().Add(time.Hour)
	_ = st.Put(ctx, pgEntry("led_pgexp_part", domain.LedgerDatasetPart, "pgexp-run", "", -1, "", "PAR1 part", later))
	_ = st.Put(ctx, pgEntry("led_pgexp_man", domain.LedgerDatasetManifest, "pgexp-run", "", -1, "", "{\"m\":1}", later))
	_ = st.Put(ctx, pgEntry("led_pgexp_tool", domain.LedgerToolResult, "pgexp-run", "t1", 0, "", "a tool result", later))
	n, err := st.ExpireDatasetEntries(ctx, []string{"led_pgexp_part", "led_pgexp_man", "led_pgexp_tool", "led_none"}, time.Now().Add(-time.Second))
	if err != nil || n != 2 {
		t.Fatalf("expired %d %v, want the two dataset entries", n, err)
	}
	for _, id := range []string{"led_pgexp_part", "led_pgexp_man"} {
		if got, _ := st.Get(ctx, id); got != nil {
			t.Fatalf("%s still readable after expiry", id)
		}
	}
	if got, _ := st.Get(ctx, "led_pgexp_tool"); got == nil {
		t.Fatal("a tool result was expired")
	}
	if n, err := st.PurgeExpired(ctx, time.Now()); err != nil || n < 2 {
		t.Fatalf("purge %d %v", n, err)
	}
	if n, err := st.ExpireDatasetEntries(ctx, nil, time.Now()); err != nil || n != 0 {
		t.Fatalf("no ids: %d %v", n, err)
	}
}
