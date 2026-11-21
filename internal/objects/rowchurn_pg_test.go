package objects_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/objects"
)

// Row churn on the per-record path (ENG-2461): one ERP record is one typed-row
// transaction (domain.TypedRowTx, what the save dispatcher opens) carrying one
// observation per mapped output, nine on the storage-baseline shipment shape.

// churnKind is the storage-baseline shipment shape: nine outputs, one indexed.
func churnKind(kind string) domain.KindSpec {
	return domain.KindSpec{Kind: kind, Table: true, Open: true, Predicates: map[string]domain.ValueSpec{
		"status":      {Type: "text"},
		"carrier":     {Type: "text"},
		"origin":      {Type: "text"},
		"destination": {Type: "text"},
		"reference":   {Type: "text"},
		"weight":      {Type: "number"},
		"total":       {Type: "number", Indexed: true},
		"shipped_at":  {Type: "date"},
		"due_at":      {Type: "date"},
	}}
}

// churnStats is what one arm leaves behind, before any vacuum.
type churnStats struct {
	heap, index, total int64
	ins, upd, hotUpd   int64
	dead, live         int64
}

func (s churnStats) String() string {
	return fmt.Sprintf("heap=%d index=%d total=%d ins=%d upd=%d hot=%d dead=%d live=%d", s.heap, s.index, s.total, s.ins, s.upd, s.hotUpd, s.dead, s.live)
}

// driveRecords writes n records of kind through the real per-record path: one
// InTypedRowTx per record, one RecordObservation per output.
func driveRecords(t *testing.T, e *env, kind string, n int) {
	t.Helper()
	ev := e.evidence("ev-"+kind, "erp")
	for i := range n {
		entity := fmt.Sprintf("%s/WH-OUT-%06d", kind, i)
		ref := fmt.Sprintf("erp:stock.picking:%d@r1#%064x", i, i)
		vals := []struct {
			pred string
			v    domain.StatementValue
		}{
			{"status", txt("done")},
			{"carrier", txt("DHL Express International")},
			{"origin", txt("WH/Stock/Shelf " + strconv.Itoa(i%40))},
			{"destination", txt("Partner Locations/Customers/Customer " + strconv.Itoa(i%300))},
			{"reference", txt(fmt.Sprintf("WH/OUT/%06d", i))},
			{"weight", num(float64(i%97) + 0.5)},
			{"total", num(float64(i%1000) * 3.25)},
			{"shipped_at", domain.StatementValue{Type: "date", Date: base.Add(time.Duration(i) * time.Minute)}},
			{"due_at", domain.StatementValue{Type: "date", Date: base.Add(time.Duration(i)*time.Minute + 48*time.Hour)}},
		}
		err := e.events.InTypedRowTx(e.ctx, func(ctx context.Context, tx domain.TypedRowTx) error {
			for j, v := range vals {
				v.v.Predicate = v.pred
				if _, err := tx.RecordObservation(ctx, domain.Observation{NamespaceID: e.ns, EntityID: entity, Predicate: v.pred,
					Value: v.v, OccurredAt: base, EvidenceID: ev, SourceRef: fmt.Sprintf("%s/%d", ref, j)}); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

// driveEdits delivers one edit of each of the n records (a new source
// revision changing its status and total, as an ERP shipment moves on), one
// typed-row transaction per record.
func driveEdits(t *testing.T, e *env, kind string, n int) {
	t.Helper()
	ev := e.evidence("ev2-"+kind, "erp")
	for i := range n {
		entity := fmt.Sprintf("%s/WH-OUT-%06d", kind, i)
		ref := fmt.Sprintf("erp:stock.picking:%d@r1#%064x", i, i+1_000_000)
		err := e.events.InTypedRowTx(e.ctx, func(ctx context.Context, tx domain.TypedRowTx) error {
			for j, v := range []struct {
				pred string
				v    domain.StatementValue
			}{{"status", txt("delivered")}, {"weight", num(float64(i%97) + 1.5)}} {
				v.v.Predicate = v.pred
				if _, err := tx.RecordObservation(ctx, domain.Observation{NamespaceID: e.ns, EntityID: entity, Predicate: v.pred,
					Value: v.v, OccurredAt: base.Add(time.Hour), EvidenceID: ev, SourceRef: fmt.Sprintf("%s/%d", ref, j)}); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

// measureChurn reads the table's size and its cumulative tuple statistics,
// waiting (up to 15 s) until the statistics report at least wantIns inserts
// and wantUpd updates. A transaction's counts are reported together, so once
// its inserts show, its updates do too.
func measureChurn(t *testing.T, e *env, kind string, wantIns, wantUpd int64) churnStats {
	t.Helper()
	tbl := objects.TableName(kind)
	var s churnStats
	deadline := time.Now().Add(15 * time.Second)
	for {
		if err := e.pool.QueryRow(e.ctx, `SELECT pg_relation_size(c.oid), pg_indexes_size(c.oid), pg_total_relation_size(c.oid),
			s.n_tup_ins, s.n_tup_upd, s.n_tup_hot_upd, s.n_dead_tup, s.n_live_tup
			FROM pg_class c JOIN pg_stat_user_tables s ON s.relid = c.oid WHERE c.oid = $1::regclass`, tbl).
			Scan(&s.heap, &s.index, &s.total, &s.ins, &s.upd, &s.hotUpd, &s.dead, &s.live); err != nil {
			t.Fatal(err)
		}
		if (s.ins >= wantIns && s.upd >= wantUpd) || time.Now().After(deadline) {
			return s
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// One record is one typed-row transaction with an observation per output: its
// object row is written once, at the end of the transaction, not once per
// observation (ENG-2461) — no update and no dead row version on a new record,
// one update per edited record — and it holds every value the record carried.
// A transaction that fails leaves neither its history nor an object row.
func TestPg_TypedRowTxWritesEachObjectRowOnce(t *testing.T) {
	const n = 50
	kind := "onceship"
	e := newEnv(t, "onceship-test", []string{kind}, churnKind(kind))
	if _, err := e.pool.Exec(e.ctx, `ALTER TABLE `+objects.TableName(kind)+` SET (autovacuum_enabled = false)`); err != nil {
		t.Fatal(err)
	}
	driveRecords(t, e, kind, n)
	s := measureChurn(t, e, kind, n, 0)
	if s.ins != n || s.upd != 0 || s.dead != 0 {
		t.Fatalf("after %d new records: %s; want %d inserts, no update, no dead row", n, s, n)
	}
	r := e.row(kind, kind+"/WH-OUT-000007")
	if r == nil || r["status__text"] != "done" || r["carrier__text"] != "DHL Express International" ||
		r["reference__text"] != "WH/OUT/000007" || r["total__number"] != float64(7)*3.25 || r["shipped_at__date"] == nil {
		t.Fatalf("object row after one transaction: %v", r)
	}

	driveEdits(t, e, kind, n)
	s = measureChurn(t, e, kind, n, n)
	if s.upd != n {
		t.Fatalf("after one edit of each record: %s; want exactly %d updates (one per record)", s, n)
	}
	if r := e.row(kind, kind+"/WH-OUT-000007"); r["status__text"] != "delivered" || r["weight__number"] != float64(7)+1.5 {
		t.Fatalf("object row after the edit: %v", r)
	}

	ev := e.evidence("ev-fail-"+kind, "erp")
	boom := errors.New("caller failed")
	err := e.events.InTypedRowTx(e.ctx, func(ctx context.Context, tx domain.TypedRowTx) error {
		for j, pred := range []string{"status", "carrier"} {
			v := txt("x")
			v.Predicate = pred
			if _, err := tx.RecordObservation(ctx, domain.Observation{NamespaceID: e.ns, EntityID: kind + "/FAILED",
				Predicate: pred, Value: v, OccurredAt: base, EvidenceID: ev, SourceRef: fmt.Sprintf("erp:failed/%d", j)}); err != nil {
				return err
			}
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("InTypedRowTx returned %v, want the caller's error", err)
	}
	if r := e.row(kind, kind+"/FAILED"); r != nil {
		t.Fatalf("a failed transaction left an object row: %v", r)
	}
	var obs int
	if err := e.pool.QueryRow(e.ctx, `SELECT count(*) FROM observations WHERE namespace_id = $1 AND entity_id = $2`,
		e.ns, kind+"/FAILED").Scan(&obs); err != nil || obs != 0 {
		t.Fatalf("a failed transaction left %d observations (%v)", obs, err)
	}
}

// Measurement arm (ENG-2461, not a gate): ROWCHURN_FILLFACTORS=100,90,70 drives
// the same records (and, with ROWCHURN_EDITS set, one edit of each) into one
// table per fillfactor and logs size and churn. Object tables keep the default
// fillfactor (100); the numbers behind that choice are in the ENG-2461 log.
func TestPg_ObjectRowChurnByFillfactor(t *testing.T) {
	arms := os.Getenv("ROWCHURN_FILLFACTORS")
	if arms == "" {
		t.Skip("ROWCHURN_FILLFACTORS not set (measurement only)")
	}
	n := 2000
	if v, err := strconv.Atoi(os.Getenv("ROWCHURN_RECORDS")); err == nil && v > 0 {
		n = v
	}
	for _, a := range strings.Split(arms, ",") {
		ff, err := strconv.Atoi(strings.TrimSpace(a))
		if err != nil {
			t.Fatal(err)
		}
		kind := fmt.Sprintf("ffarm%d", ff)
		e := newEnv(t, kind+"-test", []string{kind}, churnKind(kind))
		if _, err := e.pool.Exec(e.ctx, fmt.Sprintf(`ALTER TABLE %s SET (fillfactor = %d, autovacuum_enabled = false)`,
			objects.TableName(kind), ff)); err != nil {
			t.Fatal(err)
		}
		driveRecords(t, e, kind, n)
		wantUpd := int64(0)
		if os.Getenv("ROWCHURN_EDITS") != "" {
			driveEdits(t, e, kind, n)
			wantUpd = int64(n)
		}
		s := measureChurn(t, e, kind, int64(n), wantUpd)
		var live int64
		if err := e.pool.QueryRow(e.ctx, `SELECT coalesce(sum(pg_column_size(t.*)), 0) FROM `+objects.TableName(kind)+` t`).Scan(&live); err != nil {
			t.Fatal(err)
		}
		t.Logf("fillfactor %3d: %s | %.0f B/record total, %.0f B/record heap, %.0f B/record live tuple data",
			ff, s, float64(s.total)/float64(n), float64(s.heap)/float64(n), float64(live)/float64(n))
	}
}
