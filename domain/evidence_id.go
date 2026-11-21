package domain

import (
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/google/uuid"
)

// EvidenceIDPrefix is the prefix of every evidence id outside the database:
// proto fields, tool output, citations and logs show "ev_<uuid>".
//
// ADR-0147 D17 step 3 (owner option (a), 2026-11-21): the database stores the
// uuid alone (16 bytes in a uuid column instead of 39 in text). Every SQL site
// strips the prefix on the way in (EvidenceStorageKey, bound as $n::text::uuid)
// and adds it on the way out ('ev_' || col::text). There is no pgx codec doing
// it implicitly: a codec would prefix every uuid column of the database, and
// the per-site form keeps each conversion greppable.
const EvidenceIDPrefix = "ev_"

// NewEvidenceID mints a fresh evidence id — the only production form.
func NewEvidenceID() EvidenceID { return EvidenceID(EvidenceIDPrefix + uuid.NewString()) }

// ErrEvidenceIDForm is returned for an evidence id that is not
// "ev_<canonical lowercase uuid>" and therefore has no storage form.
var ErrEvidenceIDForm = fmt.Errorf("evidence id is not ev_<uuid>")

// EvidenceStorageKey is the uuid text the database stores for id. The id must
// be exactly "ev_" + a canonical lowercase uuid (what NewEvidenceID mints), so
// the round trip through EvidenceIDFromKey gives back the same string;
// anything else is ErrEvidenceIDForm, never rewritten (the D17 precondition).
func EvidenceStorageKey(id EvidenceID) (string, error) {
	s := string(id)
	rest, ok := strings.CutPrefix(s, EvidenceIDPrefix)
	if !ok {
		return "", fmt.Errorf("%w: %q", ErrEvidenceIDForm, s)
	}
	u, err := uuid.Parse(rest)
	if err != nil || u.String() != rest {
		return "", fmt.Errorf("%w: %q", ErrEvidenceIDForm, s)
	}
	return rest, nil
}

// EvidenceStorageKeys maps ids through EvidenceStorageKey; the first id
// without a storage form is the error.
func EvidenceStorageKeys[S ~string](ids []S) ([]string, error) {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		k, err := EvidenceStorageKey(EvidenceID(id))
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, nil
}

// EvidenceLookupKeys maps ids through EvidenceStorageKey and drops the ones
// without a storage form: for a read filter, an id that cannot be stored names
// no row, so it matches nothing rather than failing the read.
func EvidenceLookupKeys[S ~string](ids []S) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if k, err := EvidenceStorageKey(EvidenceID(id)); err == nil {
			out = append(out, k)
		}
	}
	return out
}

// SplitEvidenceDigest is the storage form of an evidence content_hash or
// source_revision (ADR-0147 D17 step 3): a lowercase 64-hex SHA-256 digest is
// stored as its 32 bytes in the *_key bytea column with "" in the text column;
// any other string (a change id, a test hash) stays in the text column with an
// empty key. JoinEvidenceDigest is the inverse, so the round trip is lossless.
func SplitEvidenceDigest(s string) (key []byte, text string) {
	if k, ok := sourceRevisionDigest(s); ok {
		return k, ""
	}
	return []byte{}, s
}

// JoinEvidenceDigest renders the stored parts back to the string.
func JoinEvidenceDigest(key []byte, text string) string {
	if len(key) > 0 {
		return hex.EncodeToString(key)
	}
	return text
}

// EvidenceIDFromKey renders a stored uuid as the evidence id; "" stays "".
func EvidenceIDFromKey(key string) EvidenceID {
	if key == "" {
		return ""
	}
	return EvidenceID(EvidenceIDPrefix + key)
}
