package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/cambrian-sh/core/domain"
)

// ADR-0165 D2 (M4-T2): the methods stager's late-bound reader passes link
// staging through to the bound reader, and says so when that reader cannot link.

type linkFake struct{ body []byte }

func (f linkFake) Get(context.Context, string) (*domain.LedgerEntry, error) {
	return &domain.LedgerEntry{ID: "led_p", Kind: domain.LedgerDatasetPart, Body: f.body}, nil
}
func (linkFake) Find(context.Context, domain.LedgerQuery) ([]domain.LedgerEntry, error) {
	return nil, nil
}
func (f linkFake) GetMeta(context.Context, string) (*domain.LedgerEntry, error) {
	return &domain.LedgerEntry{ID: "led_p", Kind: domain.LedgerDatasetPart}, nil
}
func (f linkFake) LinkBody(_ context.Context, id, dst string) (*domain.LedgerEntry, error) {
	return &domain.LedgerEntry{ID: id, Kind: domain.LedgerDatasetPart}, os.WriteFile(dst, f.body, 0o444)
}

type plainFake struct{ linkFake }

func (p plainFake) Get(ctx context.Context, id string) (*domain.LedgerEntry, error) {
	return p.linkFake.Get(ctx, id)
}

func TestLedgerReaderHolder_PassesLinkStagingThrough(t *testing.T) {
	ctx := context.Background()
	var h ledgerReaderHolder
	if _, err := h.LinkBody(ctx, "led_p", filepath.Join(t.TempDir(), "x")); !errors.Is(err, domain.ErrRunLedgerUnavailable) {
		t.Fatalf("unbound holder: %v", err)
	}
	h.bind(linkFake{body: []byte("PAR1")})
	dst := filepath.Join(t.TempDir(), "p.parquet")
	if e, err := h.LinkBody(ctx, "led_p", dst); err != nil || e == nil {
		t.Fatalf("LinkBody through the holder: %+v %v", e, err)
	}
	if b, _ := os.ReadFile(dst); string(b) != "PAR1" {
		t.Fatalf("linked %q", b)
	}

	var h2 ledgerReaderHolder
	h2.bind(struct{ domain.LedgerReader }{plainFake{linkFake{body: []byte("PAR1")}}})
	if _, err := h2.LinkBody(ctx, "led_p", filepath.Join(t.TempDir(), "y")); !errors.Is(err, domain.ErrLedgerLinkUnsupported) {
		t.Fatalf("a reader that cannot link: %v, want ErrLedgerLinkUnsupported", err)
	}
	if m, err := h2.GetMeta(ctx, "led_p"); err != nil || m == nil || m.Body != nil {
		t.Fatalf("GetMeta fallback: %+v %v", m, err)
	}
}
