package operator_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/cambrian-sh/core/api/proto"
	"github.com/cambrian-sh/core/domain"
	mcp "github.com/cambrian-sh/core/internal/infrastructure/mcp"
	"github.com/cambrian-sh/core/internal/substrate/operator"
)

type erpIn struct {
	Value string `json:"value"`
}

type erpOut struct {
	Echo string `json:"echo"`
}

type erpSessions map[string]*mcpsdk.ClientSession

func (s erpSessions) Session(id string) (*mcpsdk.ClientSession, bool) {
	sess, ok := s[id]
	return sess, ok
}

// erpServer serves "post": it blocks until the caller gives up while block is
// set (the write may land; no answer comes back), and records each call's
// action key.
type erpServer struct {
	mu    sync.Mutex
	block bool
	posts int
	keys  []string
}

func (s *erpServer) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.posts
}

func (s *erpServer) lastKey() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.keys[len(s.keys)-1]
}

func (s *erpServer) connect(t *testing.T) *mcpsdk.ClientSession {
	t.Helper()
	ctx := context.Background()
	server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "erp", Version: "1.0.0"}, nil)
	mcpsdk.AddTool(server, &mcpsdk.Tool{Name: "post", Description: "post"},
		func(c context.Context, req *mcpsdk.CallToolRequest, in erpIn) (*mcpsdk.CallToolResult, erpOut, error) {
			s.mu.Lock()
			s.posts++
			k, _ := req.Params.Meta[domain.ActionKeyMetaKey].(string)
			s.keys = append(s.keys, k)
			block := s.block
			s.mu.Unlock()
			if block {
				<-c.Done()
				return nil, erpOut{}, c.Err()
			}
			return nil, erpOut{Echo: in.Value}, nil
		})
	clientT, serverT := mcpsdk.NewInMemoryTransports()
	ss, err := server.Connect(ctx, serverT, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	sess, err := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "cambrian", Version: "1.0.0"}, nil).Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	return sess
}

// ENG-2822 end to end: a person resolves a tool call whose outcome is unknown.
// The one ToolExecutor, the real MCP handler, an in-process MCP server, the
// durable idempotency cache over the action record, and the operator plane's
// ListUnknownToolCalls / ResolveUnknownToolCall over the same record.
func TestE2E_UnknownOutcomeResolvedByAPerson(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := &erpServer{block: true}
	reg := domain.NewInMemoryToolRegistry()
	reg.Register(domain.SystemTool{Name: "mcp:erp/post", Effects: []domain.ToolEffect{domain.EffectWrite}})
	records := domain.NewMemActionRecordStore()
	newExec := func(timeout time.Duration) *domain.ToolExecutor {
		e, err := domain.NewToolExecutor(domain.ToolExecutorControls{Registry: reg, Grants: domain.NewInMemoryGrantsStore(),
			Authz: domain.AllowAllAuthorizer{}, Unrestricted: true,
			Idempotency: domain.NewDurableIdempotencyCache(time.Hour, records)},
			domain.ToolExecutor{MCPHandler: &mcp.Handler{Sessions: erpSessions{"erp": s.connect(t)}, CallTimeout: timeout},
				InlineThreshold: 1 << 20})
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	step := domain.WithStepCall(ctx, domain.StepCall{RunID: "run-2822", StepIndex: 1})
	post := func(e *domain.ToolExecutor, value string) domain.ToolCallResponse {
		return e.Execute(step, domain.ToolCallRequest{AgentID: "a", ToolName: "mcp:erp/post", ArgsJSON: []byte(`{"value":"` + value + `"}`)})
	}
	keyOf := func(value string) string {
		return domain.IdempotencyKey("run-2822", 1, "mcp:erp/post", []byte(`{"value":"`+value+`"}`))
	}

	// Two writes time out: outcome unknown.
	exec := newExec(50 * time.Millisecond)
	for _, v := range []string{"inv-retry", "inv-done"} {
		if r := post(exec, v); !r.OutcomeUnknown {
			t.Fatalf("%s: %+v", v, r)
		}
	}
	// A third was dispatched by a kernel that then stopped: nothing recorded.
	crashKey := keyOf("inv-crash")
	if _, _, err := records.Record(ctx, domain.DurableAction{Key: crashKey, Tool: "mcp:erp/post", RunID: "run-2822", StepIndex: 1, State: domain.ActionStateApproved}); err != nil {
		t.Fatal(err)
	}
	if _, err := records.Advance(ctx, crashKey, domain.ActionStateDispatched, domain.ActionUpdate{}); err != nil {
		t.Fatal(err)
	}

	// The kernel restarts; the server answers at once from now on.
	s.mu.Lock()
	s.block = false
	s.mu.Unlock()
	kernelStart := time.Now()
	exec = newExec(0)
	if r := post(exec, "inv-crash"); !r.OutcomeUnknown || s.count() != 2 {
		t.Fatalf("crash-left dispatched write was sent again: %+v, server saw %d posts", r, s.count())
	}

	svc := operator.NewService(operator.NewSpool(operator.SpoolConfig{}))
	audit := operator.NewInMemoryAuditStore()
	svc.SetCommandSources(audit, domain.NewInMemoryGrantsStore())
	svc.SetUnknownToolCalls(domain.NewUnknownToolCalls(records, kernelStart))
	opCtx := operator.ContextWithPrincipal(ctx, "alice", operator.RoleOperator)

	list, err := svc.ListUnknownToolCalls(opCtx, &pb.ListUnknownToolCallsOpRequest{})
	if err != nil || len(list.GetCalls()) != 3 {
		t.Fatalf("list: %+v %v", list, err)
	}
	for _, c := range list.GetCalls() {
		if c.GetTool() != "mcp:erp/post" || c.GetRunId() != "run-2822" || c.GetState() != "ambiguous" {
			t.Fatalf("call = %+v", c)
		}
		if strings.Contains(c.String(), "inv-") {
			t.Fatal("the listing carries the arguments")
		}
	}

	resolve := func(cmd, key, action string) error {
		_, err := svc.ResolveUnknownToolCall(opCtx, &pb.ResolveUnknownToolCallOpRequest{CommandId: cmd, Reason: "checked the ERP", Key: key, Action: action})
		return err
	}
	// retry: sent once more, under the same action key, and settles.
	if err := resolve("c1", keyOf("inv-retry"), domain.ActionResolveRetry); err != nil {
		t.Fatal(err)
	}
	if r := post(exec, "inv-retry"); r.Error != "" || s.count() != 3 {
		t.Fatalf("retry: %+v, server saw %d posts", r, s.count())
	}
	if got := s.lastKey(); got != keyOf("inv-retry") {
		t.Fatalf("re-sent under key %q, want %q", got, keyOf("inv-retry"))
	}
	if rec, _ := records.Get(ctx, keyOf("inv-retry")); rec.State != domain.ActionStateAccepted {
		t.Fatalf("retried record %s", rec.State)
	}
	// took_effect: answered with the person's word, not sent.
	if err := resolve("c2", keyOf("inv-done"), domain.ActionResolveTookEffect); err != nil {
		t.Fatal(err)
	}
	if r := post(exec, "inv-done"); r.Error != "" || !strings.Contains(string(r.ResultJSON), "took_effect") || s.count() != 3 {
		t.Fatalf("took_effect: %+v, server saw %d posts", r, s.count())
	}
	// no_effect: refused, not sent.
	if err := resolve("c3", crashKey, domain.ActionResolveNoEffect); err != nil {
		t.Fatal(err)
	}
	if r := post(exec, "inv-crash"); !strings.Contains(r.Error, domain.NotDonePrefix) || s.count() != 3 {
		t.Fatalf("no_effect: %+v, server saw %d posts", r, s.count())
	}

	if list, _ := svc.ListUnknownToolCalls(opCtx, &pb.ListUnknownToolCallsOpRequest{}); len(list.GetCalls()) != 0 {
		t.Fatalf("left after resolving: %+v", list.GetCalls())
	}
	if rows, _ := audit.Query(ctx, operator.AuditFilter{CommandID: "c3"}); len(rows) != 1 || rows[0].ActionType != "resolve_unknown_tool_call" || rows[0].Actor != "alice" {
		t.Fatalf("audit: %+v", rows)
	}
	// Resolved already: refused. Unknown key: NotFound. Bad action: InvalidArgument.
	if err := resolve("c4", crashKey, domain.ActionResolveRetry); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("resolved twice: %v", err)
	}
	if err := resolve("c5", "nope", domain.ActionResolveRetry); status.Code(err) != codes.NotFound {
		t.Fatalf("unknown key: %v", err)
	}
	if err := resolve("c6", crashKey, "undo"); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("bad action: %v", err)
	}
}

// Without a durable action record both RPCs answer Unimplemented.
func TestUnknownToolCalls_UnimplementedWithoutARecord(t *testing.T) {
	svc := operator.NewService(operator.NewSpool(operator.SpoolConfig{}))
	svc.SetCommandSources(operator.NewInMemoryAuditStore(), domain.NewInMemoryGrantsStore())
	ctx := operator.ContextWithPrincipal(context.Background(), "alice", operator.RoleOperator)
	if _, err := svc.ListUnknownToolCalls(ctx, &pb.ListUnknownToolCallsOpRequest{}); status.Code(err) != codes.Unimplemented {
		t.Fatalf("list: %v", err)
	}
	if _, err := svc.ResolveUnknownToolCall(ctx, &pb.ResolveUnknownToolCallOpRequest{CommandId: "c", Reason: "r", Key: "k", Action: "retry"}); status.Code(err) != codes.Unimplemented {
		t.Fatalf("resolve: %v", err)
	}
}
