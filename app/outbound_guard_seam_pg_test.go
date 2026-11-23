package app

import (
	"context"
	"net"
	"reflect"
	"testing"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/config"
)

// ENG-2757 end to end: a plugin is handed the kernel's configured outbound
// identifier guard — the same guard the tool executor runs — so the
// operator's kinds and its on/off apply to a plugin's own outbound path (a
// study's data request, ADR-0167 D12) too. Off ⇒ nil for both.
func TestPg_OutboundIdentifierGuardReachesPlugins(t *testing.T) {
	for _, tc := range []struct {
		name  string
		guard config.OutboundIdentifierGuardConfig
	}{
		{"narrowed", config.OutboundIdentifierGuardConfig{Enabled: true, Kinds: []string{"email"}}},
		{"off", config.OutboundIdentifierGuardConfig{Enabled: false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := retrievalScratchConfig(t)
			cfg.Execution.Tools.OutboundIdentifierGuard = tc.guard
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			lis, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			var svc KernelServices
			k, err := bootstrapKernel(ctx, cfg, lis, Options{Plugins: []Plugin{bootProbePlugin{got: &svc}}}, nil)
			if err != nil {
				_ = lis.Close()
				t.Fatalf("bootstrapKernel: %v", err)
			}
			defer k.Shutdown(context.Background())
			g := svc.OutboundIdentifierGuard
			exec := reflect.ValueOf(k.Server.ToolExecutor).Elem().FieldByName("outboundIdentifiers").Pointer()
			if !tc.guard.Enabled {
				if g != nil || exec != 0 {
					t.Fatalf("the guard is off, yet the plugin got %v and the executor %#x", g, exec)
				}
				return
			}
			if g == nil || uintptr(reflect.ValueOf(g).Pointer()) != exec {
				t.Fatalf("the plugin's guard %p is not the executor's %#x", g, exec)
			}
			// The operator narrowed the kinds to email: a phone number is not a hit.
			hits := g.Scan([]byte(`{"body":"write to quality@supplier.example or call +90 532 123 45 67"}`))
			if len(hits) != 1 || hits[0].Kind != domain.IdentifierEmail {
				t.Fatalf("hits %+v, want the one email", hits)
			}
		})
	}
}
