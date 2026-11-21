package domain

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

// ADR-0147 D17 step 3: only "ev_" + a canonical lowercase uuid has a storage
// form, and the round trip through it gives back the same string.
func TestEvidenceStorageKey_RoundTripsMintedIDs(t *testing.T) {
	for i := 0; i < 50; i++ {
		id := NewEvidenceID()
		key, err := EvidenceStorageKey(id)
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		if len(key) != 36 || strings.HasPrefix(key, EvidenceIDPrefix) {
			t.Fatalf("%s: key %q is not the bare uuid", id, key)
		}
		if back := EvidenceIDFromKey(key); back != id {
			t.Fatalf("round trip %s → %s → %s", id, key, back)
		}
	}
}

func TestEvidenceStorageKey_RefusesOtherForms(t *testing.T) {
	for _, id := range []EvidenceID{
		"", "ev-1", "ev_", "ev_r1m_1", "pgled-cite-ev", "shadow:K1",
		"0b6f2c1e-1d2a-4c3b-9e8f-7a6b5c4d3e2f",      // no prefix
		"EV_0b6f2c1e-1d2a-4c3b-9e8f-7a6b5c4d3e2f",   // prefix case
		"ev_0B6F2C1E-1D2A-4C3B-9E8F-7A6B5C4D3E2F",   // uppercase: renders back lowercase
		"ev_{0b6f2c1e-1d2a-4c3b-9e8f-7a6b5c4d3e2f}", // braces
		"ev_urn:uuid:0b6f2c1e-1d2a-4c3b-9e8f-7a6b5c4d3e2f",
		"ev_0b6f2c1e1d2a4c3b9e8f7a6b5c4d3e2f",      // no hyphens
		"ev_0b6f2c1e-1d2a-4c3b-9e8f-7a6b5c4d3e2f ", // trailing space
	} {
		if k, err := EvidenceStorageKey(id); !errors.Is(err, ErrEvidenceIDForm) {
			t.Errorf("EvidenceStorageKey(%q) = %q, %v; want ErrEvidenceIDForm", id, k, err)
		}
	}
	if EvidenceIDFromKey("") != "" {
		t.Error(`EvidenceIDFromKey("") must stay ""`)
	}
}

func TestEvidenceStorageKeys_AndLookupKeys(t *testing.T) {
	a, b := NewEvidenceID(), NewEvidenceID()
	keys, err := EvidenceStorageKeys([]EvidenceID{a, b})
	if err != nil || len(keys) != 2 || EvidenceIDFromKey(keys[0]) != a || EvidenceIDFromKey(keys[1]) != b {
		t.Fatalf("EvidenceStorageKeys = %v, %v", keys, err)
	}
	if _, err := EvidenceStorageKeys([]string{string(a), "ev-1"}); !errors.Is(err, ErrEvidenceIDForm) {
		t.Errorf("a list with an id without a storage form = %v, want ErrEvidenceIDForm", err)
	}
	got := EvidenceLookupKeys([]string{"ev-1", string(a), "", string(b)})
	if len(got) != 2 || EvidenceIDFromKey(got[0]) != a || EvidenceIDFromKey(got[1]) != b {
		t.Errorf("EvidenceLookupKeys drops only ids without a storage form, in order: %v", got)
	}
}

// Digests are stored as their bytes; anything else stays text; the inverse
// gives back the same string.
func TestSplitEvidenceDigest_IsLossless(t *testing.T) {
	digest := strings.Repeat("0f", 32)
	for _, s := range []string{
		digest, "", "chg-42", "h", "sha256:" + digest, strings.ToUpper(digest), digest[:62], digest + "00",
	} {
		key, text := SplitEvidenceDigest(s)
		if key == nil {
			t.Fatalf("%q: nil key (the column is NOT NULL; empty means no digest)", s)
		}
		if got := JoinEvidenceDigest(key, text); got != s {
			t.Errorf("%q → (%x, %q) → %q", s, key, text, got)
		}
		if s == digest {
			if len(key) != 32 || text != "" {
				t.Errorf("a digest must be stored as 32 bytes with no text, got (%d bytes, %q)", len(key), text)
			}
		} else if len(key) != 0 || text != s {
			t.Errorf("%q is not a lowercase 64-hex digest: want (empty key, the text), got (%x, %q)", s, key, text)
		}
	}
	if !bytes.Equal([]byte{}, func() []byte { k, _ := SplitEvidenceDigest(""); return k }()) {
		t.Error("an empty string has an empty key")
	}
}
