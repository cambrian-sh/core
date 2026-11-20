package postgres

import (
	"os"
	"strings"
	"testing"
)

// ENG-1103 guard: RecordObservation takes the entity's object lock inside its
// INSERT (the insert reads FROM the lock CTE) and calls the locked maintainer;
// the unlocked ApplyStateTx there would take the lock a second time, and an
// insert without the CTE would skip it.
func TestRecordObservation_LocksInsideTheInsert(t *testing.T) {
	src, err := os.ReadFile("event_store.go")
	if err != nil {
		t.Fatal(err)
	}
	s := string(src)
	// RecordObservation and the TypedRowTx writer both run recordObservationTx
	// (ENG-2322), which holds the insert.
	for file, caller := range map[string]string{
		"event_store.go":  "func (s *PgEventStore) RecordObservation(",
		"typed_row_tx.go": "func (t *pgTypedRowTx) RecordObservation(",
	} {
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		f := string(b)
		j := strings.Index(f, caller)
		if j < 0 {
			t.Fatalf("%s not found in %s", caller, file)
		}
		fn := f[j:]
		if !strings.Contains(fn[:strings.Index(fn, "\n}\n")], "recordObservationTx(") {
			t.Errorf("%s must write through recordObservationTx", caller)
		}
	}
	i := strings.Index(s, "func (s *PgEventStore) recordObservationTx(")
	if i < 0 {
		t.Fatal("recordObservationTx not found")
	}
	body := s[i:]
	body = body[:strings.Index(body, "\n}\n")]
	for _, want := range []string{`objects.LockedInsertCTE("$17")`, "FROM l", "objects.EntityLockKey(ns, ob.EntityID)", "objects.ApplyLockedStateTx("} {
		if !strings.Contains(body, want) {
			t.Errorf("RecordObservation lacks %s", want)
		}
	}
	if strings.Contains(body, "objects.ApplyStateTx(") {
		t.Error("RecordObservation must use ApplyLockedStateTx (its insert holds the lock)")
	}
}
