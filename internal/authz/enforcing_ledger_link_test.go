package authz

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/cambrian-sh/core/domain"
)

// ADR-0165 D2 (M4-T2): read-only link staging reads an entry's metadata and links
// its body through the enforced reader. Both are fenced exactly as Get: no
// predicate fails closed, a forbidden entry is absent and no link is made.

// linkingLedger is memLedger plus file-backed bodies (domain.LedgerBodyLinker).
type linkingLedger struct {
	memLedger
	linked []string
}

func (m *linkingLedger) GetMeta(ctx context.Context, id string) (*domain.LedgerEntry, error) {
	e, err := m.Get(ctx, id)
	if e != nil {
		e.Body = nil
	}
	return e, err
}

func (m *linkingLedger) LinkBody(ctx context.Context, id, dst string) (*domain.LedgerEntry, error) {
	e, err := m.Get(ctx, id)
	if err != nil || e == nil {
		return nil, err
	}
	m.linked = append(m.linked, id)
	return e, os.WriteFile(dst, e.Body, 0o444)
}

func TestEnforcingLedger_LinkBodyIsFenced(t *testing.T) {
	inner := &linkingLedger{memLedger: memLedger{rows: []domain.LedgerEntry{
		{ID: "led_part", Kind: domain.LedgerDatasetPart, Tags: []string{"ops"}, Body: []byte("PAR1")},
		{ID: "led_hr_part", Kind: domain.LedgerDatasetPart, Tags: []string{"hr"}, Body: []byte("PAR1-hr")},
	}}}
	l := NewEnforcingLedger(inner, nil)
	dir := t.TempDir()

	if _, err := l.GetMeta(context.Background(), "led_part"); !errors.Is(err, ErrScopeMissing) {
		t.Fatalf("GetMeta without a predicate: %v, want ErrScopeMissing", err)
	}
	if _, err := l.LinkBody(context.Background(), "led_part", filepath.Join(dir, "a")); !errors.Is(err, ErrScopeMissing) {
		t.Fatalf("LinkBody without a predicate: %v, want ErrScopeMissing", err)
	}

	ctx := domain.WithScope(context.Background(), &domain.TagPredicate{ForbiddenTags: []string{"hr"}})
	meta, err := l.GetMeta(ctx, "led_part")
	if err != nil || meta == nil || meta.Body != nil || meta.Kind != domain.LedgerDatasetPart {
		t.Fatalf("GetMeta = %+v, %v; want the entry without its body", meta, err)
	}
	if got, err := l.GetMeta(ctx, "led_hr_part"); got != nil || err != nil {
		t.Fatalf("a forbidden entry's metadata must read as absent, got %+v, %v", got, err)
	}
	dst := filepath.Join(dir, "hr.parquet")
	if got, err := l.LinkBody(ctx, "led_hr_part", dst); got != nil || err != nil {
		t.Fatalf("a forbidden entry must not be linked, got %+v, %v", got, err)
	}
	if _, err := os.Stat(dst); !os.IsNotExist(err) || slices.Contains(inner.linked, "led_hr_part") {
		t.Fatalf("a link was made for a forbidden entry (stat %v, linked %v)", err, inner.linked)
	}
	ok := filepath.Join(dir, "part.parquet")
	if got, err := l.LinkBody(ctx, "led_part", ok); err != nil || got == nil {
		t.Fatalf("LinkBody of a readable part: %+v, %v", got, err)
	}
	if b, _ := os.ReadFile(ok); string(b) != "PAR1" {
		t.Fatalf("linked body = %q", b)
	}

	// A raw store that cannot link: LinkBody says so, GetMeta falls back to Get.
	plain := NewEnforcingLedger(&memLedger{rows: inner.rows}, nil)
	if _, err := plain.LinkBody(ctx, "led_part", filepath.Join(dir, "x")); !errors.Is(err, domain.ErrLedgerLinkUnsupported) {
		t.Fatalf("LinkBody over a non-linking store: %v, want ErrLedgerLinkUnsupported", err)
	}
	if m, err := plain.GetMeta(ctx, "led_part"); err != nil || m == nil || m.Body != nil {
		t.Fatalf("GetMeta fallback = %+v, %v", m, err)
	}
}

func TestRequestedClassification_DropsPlatformOnly(t *testing.T) {
	got := RequestedClassification([]string{"ops", domain.LedgerTagPlatformOnly, domain.OwnerTag("a")})
	if len(got) != 1 || got[0] != "ops" {
		t.Fatalf("RequestedClassification = %v; the platform-only mark is kernel-stamped, never requested", got)
	}
}
