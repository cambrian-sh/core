package migrate

import "testing"

// CAMBR-DF234: idx_evidence_latest_by_source must match LatestBySourceKey's WHERE
// and ORDER BY (postgres latestEvidenceBySourceKey) column for column, in order:
// the three key columns, then ingested_at and id. Another order leaves the read
// to a sort or to idx_evidence_ingested_at with a filter.
func TestCAMBR_DF234_EvidenceLatestIndexMatchesTheLatestBySourceKeyRead(t *testing.T) {
	for _, ix := range concurrentIndexes {
		if ix.name != "idx_evidence_latest_by_source" {
			continue
		}
		if ix.table != "evidence" || ix.using != "(namespace_id, source_id, source_key, ingested_at, id)" {
			t.Fatalf("idx_evidence_latest_by_source = %+v, want evidence (namespace_id, source_id, source_key, ingested_at, id)", ix)
		}
		return
	}
	t.Fatal("idx_evidence_latest_by_source is not in concurrentIndexes")
}
