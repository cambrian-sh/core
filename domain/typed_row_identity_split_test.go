package domain

import (
	"bytes"
	"encoding/hex"
	"strings"
	"testing"
)

// ADR-0147 D17 step 2: the store keeps a typed row's identity only as its
// parts, so the split must be lossless for every string a writer can send —
// a ref split and rendered back is the same ref, byte for byte.
func TestSplitTypedRowRef_RoundTripsEveryRef(t *testing.T) {
	digest := strings.Repeat("ab", 32)
	for _, ref := range []string{
		"",
		"direct-ref",
		"x:K1:e:p@r3#" + digest,
		"x:K2:e:p@r2",                          // legacy @r<n>
		"x:K3:e:p@r4#chg-42",                   // change-log id
		"a@rb:e:p@r1#" + digest,                // "@r" inside the base
		"x@r3#" + strings.ToUpper(digest),      // uppercase hex is not the digest form
		"x@r3#" + digest[:62],                  // too short for a digest
		"x@r007",                               // non-canonical revision
		"x@r0#d",                               // revision 0
		"x@r3#",                                // empty source revision
		"mail:bob@r3x",                         // not digits to the end
		"x@r1234567890",                        // does not fit the column
		"x@r999999999#" + digest + digest[:2],  // 66 hex chars
		"ingress:shop:SO-1:order/SO-1:qty@r12", // legacy
	} {
		id := SplitTypedRowRef(ref)
		if got := id.SourceRef(); got != ref {
			t.Errorf("SplitTypedRowRef(%q).SourceRef() = %q", ref, got)
		}
		// The stored columns rebuild the same identity.
		var rev *int32
		if id.MappingRevision > 0 {
			r := int32(id.MappingRevision)
			rev = &r
		}
		var text *string
		if id.SourceRevisionText != "" {
			text = &id.SourceRevisionText
		}
		if got := TypedRowIdentityOf(id.BaseRef, rev, id.SourceRevisionKey, text).SourceRef(); got != ref {
			t.Errorf("TypedRowIdentityOf(columns of %q).SourceRef() = %q", ref, got)
		}
	}
}

// The parts: a digest source revision is stored as 32 bytes, anything else as
// text, and a ref that is not revision-qualified is a whole base.
func TestSplitTypedRowRef_Parts(t *testing.T) {
	digest := strings.Repeat("0f", 32)
	key, _ := hex.DecodeString(digest)
	for _, tc := range []struct {
		ref  string
		base string
		rev  int
		key  []byte
		text string
	}{
		{"x@r3#" + digest, "x", 3, key, ""},
		{"x@r4#chg-42", "x", 4, nil, "chg-42"},
		{"x@r2", "x", 2, nil, ""},
		{"a@r5:x@r1#d", "a@r5:x", 1, nil, "d"},
		{"plain", "plain", 0, nil, ""},
		{"x@r007", "x@r007", 0, nil, ""},
		{"", "", 0, nil, ""},
	} {
		id := SplitTypedRowRef(tc.ref)
		if id.BaseRef != tc.base || id.MappingRevision != tc.rev || !bytes.Equal(id.SourceRevisionKey, tc.key) || id.SourceRevisionText != tc.text {
			t.Errorf("SplitTypedRowRef(%q) = %+v, want base %q rev %d key %x text %q", tc.ref, id, tc.base, tc.rev, tc.key, tc.text)
		}
	}
	if got := SplitTypedRowRef("x@r3#" + digest).SourceRevision(); got != digest {
		t.Errorf("SourceRevision() = %q, want the digest in lowercase hex", got)
	}
}
