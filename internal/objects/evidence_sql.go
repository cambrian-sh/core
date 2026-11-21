package objects

// Evidence ids are stored as uuid and shown as "ev_<uuid>" (ADR-0147 D17 step 3,
// owner option (a)): a read renders the column with EvidenceIDSQL (or spells
// COALESCE('ev_' || col::text, '') where NULL must read as ""), a write or
// filter binds domain.EvidenceStorageKey(id) cast with ::text::uuid. Both
// directions are spelled at each SQL site — no pgx codec does it implicitly.

// EvidenceIDSQL renders the uuid evidence-id expression col as the external id
// ('ev_' || col::text); NULL stays NULL.
func EvidenceIDSQL(col string) string { return "('ev_' || " + col + "::text)" }

// EvidenceDigestSQL renders an evidence digest column pair — col is
// "content_hash" or "source_revision", alias the evidence alias ("" for none) —
// as the string domain.SplitEvidenceDigest split: the key's hex when the key
// is non-empty, else the text (ADR-0147 D17 step 3, migration 0082).
func EvidenceDigestSQL(alias, col string) string {
	p := ""
	if alias != "" {
		p = alias + "."
	}
	return "(CASE WHEN octet_length(" + p + col + "_key) > 0 THEN encode(" + p + col + "_key, 'hex') ELSE " + p + col + " END)"
}
