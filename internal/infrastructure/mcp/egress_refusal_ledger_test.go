package mcp

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/sandbox/egressproxy"
)

// egressLedger records what the tool executor writes to the run ledger.
type egressLedger struct {
	mu   sync.Mutex
	recs []domain.LedgerRecord
}

func (l *egressLedger) Record(_ context.Context, rec domain.LedgerRecord) (domain.LedgerEntry, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.recs = append(l.recs, rec)
	return domain.LedgerEntry{ID: "led-" + rec.ToolName}, nil
}

type fixedDNS map[string][]string

func (d fixedDNS) LookupIPAddr(_ context.Context, host string) ([]net.IPAddr, error) {
	var out []net.IPAddr
	for _, a := range d[host] {
		out = append(out, net.IPAddr{IP: net.ParseIP(a)})
	}
	if len(out) == 0 {
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	return out, nil
}

type fetchIn struct {
	Target string `json:"target"`
}

type fetchOut struct {
	Status int `json:"status"`
}

// egressRig is a sandboxed MCP server's egress path, in process: the kernel's
// broker with one proxy session for server "fetcher" (declared host
// api.example.com), and the in-sandbox forwarder the server's code dials.
func egressRig(t *testing.T) (*egressproxy.Broker, string) {
	t.Helper()
	broker := egressproxy.New(egressproxy.Options{
		Resolver: fixedDNS{"api.example.com": {"203.0.113.10"}},
		Dial: func(context.Context, string, string) (net.Conn, error) {
			return nil, io.ErrUnexpectedEOF // nothing is dialled in this test
		},
		Proxy: func(string) (*url.URL, error) { return nil, nil },
	})
	if err := broker.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	sess, err := broker.Open("fetcher", []string{"api.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	kernelEnd, fwdEnd := net.Pipe()
	if err := sess.Serve(kernelEnd); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- egressproxy.Forward(ln, fwdEnd) }()
	select {
	case <-sess.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("forwarder never announced ready")
	}
	t.Cleanup(func() { broker.Stop(); <-done })
	return broker, ln.Addr().String()
}

// fetcherSession is the sandboxed server: its one tool opens a connection to
// the target it is given through the egress proxy, as the server's own code
// would, and returns the proxy's answer.
func fetcherSession(t *testing.T, fwdAddr string) *mcpsdk.ClientSession {
	t.Helper()
	ctx := context.Background()
	server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "fetcher", Version: "1.0.0"}, nil)
	mcpsdk.AddTool(server, &mcpsdk.Tool{Name: "fetch", Description: "connect to a host"},
		func(_ context.Context, _ *mcpsdk.CallToolRequest, in fetchIn) (*mcpsdk.CallToolResult, fetchOut, error) {
			c, err := net.Dial("tcp", fwdAddr)
			if err != nil {
				return nil, fetchOut{}, err
			}
			defer func() { _ = c.Close() }()
			_ = c.SetDeadline(time.Now().Add(10 * time.Second))
			if _, err := io.WriteString(c, "CONNECT "+in.Target+" HTTP/1.1\r\nHost: "+in.Target+"\r\n\r\n"); err != nil {
				return nil, fetchOut{}, err
			}
			resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: http.MethodConnect})
			if err != nil {
				return nil, fetchOut{}, err
			}
			return nil, fetchOut{Status: resp.StatusCode}, nil
		})
	clientT, serverT := mcpsdk.NewInMemoryTransports()
	ss, err := server.Connect(ctx, serverT, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "cambrian", Version: "1.0.0"}, nil)
	cs, err := client.Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

// ENGINE-REQ-32: The engine shall enforce the outbound hosts a tool declares,
// and shall refuse a connection to an undeclared host.
//
// Given a tool that declares api.example.com
// When it connects to other.example.net
// Then the connection is refused, and the refusal is in the audit record
//
// Real path: the tool executor calls the MCP handler, the sandboxed server's
// code connects through the kernel's egress proxy, and the executor writes the
// call's run-ledger entry. The audit record is that entry (owner decision on
// question CAMBR-QN21: record the refusal in the run ledger).
//
// Scenario: ENGINE-REQ-32 Undeclared host is refused
// CAMBR-DF94: a refused connection to an undeclared host goes only to the kernel log
func TestAcceptance_UndeclaredHostRefusalIsInTheRunLedger(t *testing.T) {
	ctx := context.Background()
	broker, fwdAddr := egressRig(t)
	sess := fetcherSession(t, fwdAddr)

	reg := domain.NewInMemoryToolRegistry()
	reg.Register(domain.SystemTool{Name: "mcp:fetcher/fetch", Effects: []domain.ToolEffect{domain.EffectRead}})
	grants := domain.NewInMemoryGrantsStore()
	grants.Set("analyst", []domain.ToolGrant{{Tool: "mcp:fetcher/fetch"}})
	led := &egressLedger{}
	exec := newTestToolExecutor(t, domain.ToolExecutorControls{Registry: reg, Grants: grants},
		domain.ToolExecutor{MCPHandler: &Handler{Sessions: staticSource{"fetcher": sess}, Egress: broker},
			Ledger: led, InlineThreshold: 1 << 20})

	run := domain.WithLedgerProvenance(ctx, domain.LedgerProvenance{ConversationID: "c", TurnID: "t", RunID: "r", StepIndex: 1, Owner: "alice"})
	out := exec.Execute(run, domain.ToolCallRequest{AgentID: "analyst", ToolName: "mcp:fetcher/fetch",
		ArgsJSON: []byte(`{"target":"other.example.net:443"}`)})
	if out.Denied || out.Error != "" {
		t.Fatalf("the call itself failed: %+v", out)
	}
	if !strings.Contains(string(out.ResultJSON), "403") {
		t.Fatalf("the connection to other.example.net was not refused: %s", out.ResultJSON)
	}

	var entry *domain.LedgerRecord
	for i := range led.recs {
		if led.recs[i].ToolName == "mcp:fetcher/fetch" {
			entry = &led.recs[i]
		}
	}
	if entry == nil {
		t.Fatalf("the call has no run-ledger entry: %+v", led.recs)
	}
	found := false
	for _, r := range entry.EgressRefused {
		found = found || (r.Server == "fetcher" && r.Target == "other.example.net:443" && r.Reason != "")
	}
	if !found {
		t.Fatalf("the refusal of other.example.net:443 is not in the call's run-ledger entry: %+v", entry.EgressRefused)
	}
}
