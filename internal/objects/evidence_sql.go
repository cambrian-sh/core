package objects

// Evidence ids are stored as uuid and shown as "ev_<uuid>" (ADR-0147 D17 step 3,
// owner option (a)): a read renders the column with EvidenceIDSQL /
// EvidenceIDOrEmptySQL, a write or filter binds domain.EvidenceStorageKey(id)
// through EvidenceKeyParam. Both directions are spelled at each SQL site — no
// pgx codec does it implicitly.

// EvidenceIDSQL renders the uuid evidence-id expression col as the external id
// ('ev_' || col::text); NULL stays NULL.
func EvidenceIDSQL(col string) string { return "('ev_' || " + col + "::text)" }

// EvidenceIDOrEmptySQL is EvidenceIDSQL with NULL rendered as ”.
func EvidenceIDOrEmptySQL(col string) string { return "COALESCE('ev_' || " + col + "::text, '')" }

// EvidenceKeyParam is the uuid form of a bound evidence storage key: param is
// "$n" carrying domain.EvidenceStorageKey's text (sent as text, cast here).
func EvidenceKeyParam(param string) string { return param + "::text::uuid" }

// EvidenceKeysParam is EvidenceKeyParam for a bound []string of storage keys.
func EvidenceKeysParam(param string) string { return param + "::text[]::uuid[]" }

// EvidenceDigestSQL renders an evidence digest column pair — col is
// "content_hash" or "source_revision", alias the evidence alias ("" for none) —
// as the string domain.JoinEvidenceDigest gives: the key's hex when the key is
// non-empty, else the text (ADR-0147 D17 step 3, migration 0082).
func EvidenceDigestSQL(alias, col string) string {
	p := ""
	if alias != "" {
		p = alias + "."
	}
	return "(CASE WHEN octet_length(" + p + col + "_key) > 0 THEN encode(" + p + col + "_key, 'hex') ELSE " + p + col + " END)"
}
