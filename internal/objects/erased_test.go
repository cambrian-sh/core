package objects

import (
	"testing"

	"github.com/cambrian-sh/core/domain"
)

// An erased input is reported only to a reader who could have read the row:
// its evidence classification, and with its row classification added the same
// parties (ADR-0158 D2, ADR-0161 D12).
func TestErasedReadable_FencesLikeTheRow(t *testing.T) {
	ops := &domain.TagPredicate{RequiredTags: []string{"ops"}}
	if !erasedReadable(ops, []string{"ops"}, nil, nil) {
		t.Fatal("a reader of ops must be told about an erased ops row")
	}
	if erasedReadable(ops, []string{"hr"}, nil, nil) {
		t.Fatal("a reader without hr was told about an erased hr row")
	}
	noFinance := &domain.TagPredicate{ForbiddenTags: []string{"finance"}}
	if erasedReadable(noFinance, []string{"ops"}, nil, []string{"finance"}) {
		t.Fatal("the row classification must narrow who is told")
	}
	if !erasedReadable(&domain.TagPredicate{Bypass: true}, []string{"hr"}, nil, []string{"finance"}) {
		t.Fatal("a bypass reader is told about every erased input")
	}
}
