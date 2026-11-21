package domain

import (
	"strings"
	"testing"
)

// ParseRevisionQualifiedRef is the rule the ADR-0161 D11 clock backfill also
// applies in SQL (typedRowRefPattern); the backfill's Pg test feeds the same
// cases to Postgres.
func TestParseRevisionQualifiedRef(t *testing.T) {
	for _, tc := range []struct {
		ref    string
		base   string
		rev    int
		srcRev string
		ok     bool
	}{
		{"x:K1:e:p@r3#rev-9", "x:K1:e:p", 3, "rev-9", true},
		{"x:K2:e:p@r2", "x:K2:e:p", 2, "", true}, // legacy @r<n>: source revision unknown
		{"ingress:SO-1:order/1:status@r12#ab12cd", "ingress:SO-1:order/1:status", 12, "ab12cd", true},
		{"mail:bob@r3x", "", 0, "", false},  // not digits to the end
		{"a@r3#", "", 0, "", false},         // empty source revision
		{"a@r0#x", "", 0, "", false},        // revisions start at 1
		{"@r3#x", "", 0, "", false},         // no base
		{"plain-ref", "", 0, "", false},     // a direct writer's ref
		{"a@r1234567890", "", 0, "", false}, // does not fit the column
		{"a@r5:x@r1#d", "a@r5:x", 1, "d", true},
	} {
		base, rev, src, ok := ParseRevisionQualifiedRef(tc.ref)
		if ok != tc.ok || base != tc.base || rev != tc.rev || src != tc.srcRev {
			t.Errorf("ParseRevisionQualifiedRef(%q) = (%q, %d, %q, %v), want (%q, %d, %q, %v)",
				tc.ref, base, rev, src, ok, tc.base, tc.rev, tc.srcRev, tc.ok)
		}
	}
}

// The typed identity columns may not contradict the revision-qualified ref
// that is the row's idempotency key (ADR-0161 D5).
func TestCheckTypedRowIdentity(t *testing.T) {
	ok := []struct {
		ref string
		c   TypedRowClocks
	}{
		{"x@r3#d1", TypedRowClocks{MappingRevision: 3, SourceRevision: "d1"}},
		{"x@r2", TypedRowClocks{MappingRevision: 2}},
		{"x@r2#d", TypedRowClocks{}}, // no typed revision given: the store takes the ref's
		{"plain", TypedRowClocks{}},  // ref not qualified, no clocks
	}
	for _, tc := range ok {
		if err := CheckTypedRowIdentity(tc.ref, tc.c); err != nil {
			t.Errorf("CheckTypedRowIdentity(%q, %+v) = %v, want nil", tc.ref, tc.c, err)
		}
	}
	bad := []struct {
		ref, want string
		c         TypedRowClocks
	}{
		{"x@r3#d1", "mapping_revision 4", TypedRowClocks{MappingRevision: 4, SourceRevision: "d1"}},
		{"x@r3#d1", "source_revision \"d2\"", TypedRowClocks{MappingRevision: 3, SourceRevision: "d2"}},
		{"x@r3", "source_revision \"d\"", TypedRowClocks{MappingRevision: 3, SourceRevision: "d"}},
		{"x", "negative", TypedRowClocks{MappingRevision: -1}},
		// ADR-0147 D17: the revision columns are the identity's parts, so an
		// unqualified ref may carry none and a source revision alone must agree.
		{"plain", "not revision-qualified", TypedRowClocks{MappingRevision: 4, SourceRevision: "z"}},
		{"plain", "not revision-qualified", TypedRowClocks{SourceRevision: "z"}},
		{"x@r007", "not revision-qualified", TypedRowClocks{MappingRevision: 7}}, // non-canonical: a whole base
		{"x@r2#d", "source_revision \"e\"", TypedRowClocks{SourceRevision: "e"}},
	}
	for _, tc := range bad {
		err := CheckTypedRowIdentity(tc.ref, tc.c)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("CheckTypedRowIdentity(%q, %+v) = %v, want an error naming %q", tc.ref, tc.c, err, tc.want)
		}
	}
}
