package stagedinputs_test

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/authz"
	"github.com/cambrian-sh/core/internal/stagedinputs"
)

// ADR-0165 D2 (M4-T2): the per-call dataset cap and the copy fallback of a store
// that cannot link.

func partRow(id, name string, body []byte) domain.LedgerEntry {
	return domain.LedgerEntry{ID: id, Kind: domain.LedgerDatasetPart, Tags: []string{"ops"},
		Args: json.RawMessage(`{"path":"` + name + `"}`), SizeBytes: int64(len(body)), Body: body}
}

// plainLedger hides memLedger's linking methods: a store without file-backed bodies.
type plainLedger struct{ m *memLedger }

func (p plainLedger) Get(ctx context.Context, id string) (*domain.LedgerEntry, error) {
	return p.m.Get(ctx, id)
}
func (p plainLedger) Find(ctx context.Context, q domain.LedgerQuery) ([]domain.LedgerEntry, error) {
	return p.m.Find(ctx, q)
}

func datasetFixture(t *testing.T, cfg stagedinputs.Config, raw domain.LedgerReader, led *memLedger) *fixture {
	t.Helper()
	reg := domain.NewInMemoryToolRegistry()
	reg.Register(domain.SystemTool{Name: sandboxTool, StagedInputs: true, Effects: []domain.ToolEffect{domain.EffectRead}})
	cfg.Root = t.TempDir()
	h := &sandboxHandler{}
	ex := newTestToolExecutor(t, domain.ToolExecutorControls{Registry: reg, Unrestricted: true, Authz: forbidSecret{}},
		domain.ToolExecutor{Handler: h, MCPHandler: h, InlineThreshold: 1 << 20,
			Stager: stagedinputs.New(cfg, authz.NewEnforcingLedger(raw, nil))})
	ex.Ledger = led
	return &fixture{exec: ex, handler: h, ledger: led, root: cfg.Root}
}

func TestStager_DatasetPartsOverTheDatasetCapAreRefused(t *testing.T) {
	a, b := bytes.Repeat([]byte("a"), 600), bytes.Repeat([]byte("b"), 600)
	led := &memLedger{rows: map[string]domain.LedgerEntry{
		"led_p1": partRow("led_p1", "p1.parquet", a), "led_p2": partRow("led_p2", "p2.parquet", b),
	}}
	f := datasetFixture(t, stagedinputs.Config{MaxTotalBytes: 100, MaxDatasetBytes: 1000}, led, led)
	resp := f.run(t, "led_p1", "led_p2")
	if !resp.Denied || !strings.Contains(resp.DenyReason, "max_staged_bytes") {
		t.Fatalf("1200 bytes of parts over a 1000-byte dataset cap must be refused by name, got denied=%v %q", resp.Denied, resp.DenyReason)
	}
	if len(f.handler.calls) != 0 || len(runDirs(t, f.root)) != 0 || len(led.links) != 0 {
		t.Fatalf("a refused call ran or left something: calls %v dirs %v links %v", f.handler.calls, runDirs(t, f.root), led.links)
	}
	// Under the dataset cap both are linked, though together they are 12x the copy cap.
	f = datasetFixture(t, stagedinputs.Config{MaxTotalBytes: 100, MaxDatasetBytes: 2000}, led, led)
	if resp := f.run(t, "led_p1", "led_p2"); resp.Denied || resp.Error != "" {
		t.Fatalf("parts under the dataset cap: %q %q", resp.DenyReason, resp.Error)
	}
	if f.handler.seenFiles["p1.parquet"] != string(a) || f.handler.seenFiles["p2.parquet"] != string(b) || len(led.links) != 2 {
		t.Fatalf("staged %v, links %v", a5Keys(f.handler.seenFiles), led.links)
	}
}

func TestStager_PartThatCannotBeLinkedIsCopiedOnlyUnderTheCopyCap(t *testing.T) {
	small, big := []byte("PAR1-small"), bytes.Repeat([]byte("B"), 500)
	led := &memLedger{rows: map[string]domain.LedgerEntry{
		"led_small": partRow("led_small", "small.parquet", small), "led_big": partRow("led_big", "big.parquet", big),
	}}
	f := datasetFixture(t, stagedinputs.Config{MaxTotalBytes: 100}, plainLedger{led}, led)
	if resp := f.run(t, "led_small"); resp.Denied || resp.Error != "" {
		t.Fatalf("a small part on a store that cannot link is staged as a file: %q %q", resp.DenyReason, resp.Error)
	}
	if f.handler.seenFiles["small.parquet"] != string(small) {
		t.Fatalf("staged %v", a5Keys(f.handler.seenFiles))
	}
	resp := f.run(t, "led_big")
	if !resp.Denied || !strings.Contains(resp.DenyReason, "cannot be linked") {
		t.Fatalf("a part over the copy cap that cannot be linked must be refused, got denied=%v %q", resp.Denied, resp.DenyReason)
	}
}
