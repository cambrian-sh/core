package app

import (
	"context"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// routableIPv4 returns one non-loopback IPv4 address of this host, or "".
func routableIPv4(t *testing.T) string {
	t.Helper()
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	for _, a := range addrs {
		ipn, ok := a.(*net.IPNet)
		if ok && ipn.IP.To4() != nil && !ipn.IP.IsLoopback() && !ipn.IP.IsLinkLocalUnicast() {
			return ipn.IP.String()
		}
	}
	return ""
}

// Acceptance: "Given the MCP endpoint is turned on with no address set, When
// the kernel starts, Then it listens on loopback only and a call without a
// named credential is refused."
//
// Real path: startMCPEndpoint (the boot step) with the shared listener policy
// (serveHTTP) and the real mcpserve handler. No bind address is set in the
// configuration, and no TLS and no insecure opt-in either.
// Scenario: ENGINE-REQ-17 Listener defaults to loopback
func TestStartMCPEndpoint_NoAddressListensOnLoopbackAndRefusesAnonymousCalls(t *testing.T) {
	port := freeLoopbackPort(t)
	cfg := mcpCfg("", false, port)
	srv, err := startMCPEndpoint(cfg, domain.PublishedToolSurface{}, nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("the MCP endpoint did not start with no address set: %v", err)
	}
	if srv == nil {
		t.Fatal("an enabled endpoint returned no server")
	}
	t.Cleanup(func() { _ = srv.Close() })

	p := strconv.Itoa(port)
	// Loopback answers.
	c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", p), 2*time.Second)
	if err != nil {
		t.Fatalf("the endpoint is not on loopback: %v", err)
	}
	_ = c.Close()
	// Another interface of this host does not.
	if ip := routableIPv4(t); ip != "" {
		if c, err := net.DialTimeout("tcp", net.JoinHostPort(ip, p), 2*time.Second); err == nil {
			_ = c.Close()
			t.Fatalf("the endpoint answers on the routable address %s: it must listen on loopback only", ip)
		}
	} else {
		t.Log("this host has no routable IPv4 address; only the loopback part is checked")
	}

	// A call with no credential, and a call with a credential that names no
	// client, are refused.
	body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`
	for name, auth := range map[string]string{"no credential": "", "unnamed credential": "Bearer not-an-issued-token"} {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1:"+p+"/mcp", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		resp, err := http.DefaultClient.Do(req)
		cancel()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s: status %d, want 401", name, resp.StatusCode)
		}
	}
}
