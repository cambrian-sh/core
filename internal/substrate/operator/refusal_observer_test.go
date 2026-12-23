package operator_test

import (
	"context"
	"sync"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/substrate/operator"
)

// recordingRefusals is an OperatorRefusalObserver that keeps what it hears.
type recordingRefusals struct {
	mu   sync.Mutex
	seen []domain.OperatorRefusal
}

func (r *recordingRefusals) ObserveOperatorRefusal(_ context.Context, x domain.OperatorRefusal) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seen = append(r.seen, x)
}

func (r *recordingRefusals) all() []domain.OperatorRefusal {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]domain.OperatorRefusal(nil), r.seen...)
}

// ADR-2108 confirmation (core): the role gate offers a refusal to a registered
// observer, and offers nothing for an allowed call or an unauthenticated one.
// Both refusals of the gate are covered: a viewer calling a command and a
// member calling a method outside its own surfaces.
func TestRoleGate_OffersEachRefusalToItsObservers(t *testing.T) {
	idp := newIDP()
	if _, err := idp.EnsureAccount(context.Background(), "member", "pw", nil); err != nil {
		t.Fatal(err)
	}
	obsA, obsB := &recordingRefusals{}, &recordingRefusals{}
	unary := operator.UnaryAuthInterceptor(idp, nil, nil, obsA, nil, obsB)
	call := func(token, method string) error {
		_, err := unary(ctxWithToken(token), nil, &grpc.UnaryServerInfo{FullMethod: method},
			func(context.Context, any) (any, error) { return nil, nil })
		return err
	}
	const write = "/cambrian.OperatorConsole/SetToolGrant"
	viewer, member, op := login(t, idp, "viewer", "pw"), login(t, idp, "member", "pw"), login(t, idp, "op", "pw")

	// Allowed calls and an unauthenticated one: nothing is offered.
	if err := call(op, write); err != nil {
		t.Fatalf("operator write: %v", err)
	}
	if err := call(viewer, "/cambrian.OperatorConsole/WhoAmI"); err != nil {
		t.Fatalf("viewer read: %v", err)
	}
	if err := call("not-a-token", write); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("unauthenticated write: %v", err)
	}
	if got := obsA.all(); len(got) != 0 {
		t.Fatalf("offered without a role refusal: %+v", got)
	}

	// The viewer's write is refused and offered to every observer.
	if err := call(viewer, write); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("viewer write: %v, want PermissionDenied", err)
	}
	for name, o := range map[string]*recordingRefusals{"a": obsA, "b": obsB} {
		got := o.all()
		if len(got) != 1 {
			t.Fatalf("observer %s heard %d refusals, want 1", name, len(got))
		}
		r := got[0]
		if r.Method != write || r.Principal.IsZero() ||
			r.PlaneRole != string(operator.RoleViewer) || len(r.Roles) != 1 || r.Roles[0] != "viewer" ||
			r.Reason == "" || r.At.IsZero() {
			t.Fatalf("observer %s heard %+v", name, r)
		}
	}

	// A member outside its own surfaces: refused and offered too.
	if err := call(member, write); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("member write: %v, want PermissionDenied", err)
	}
	if got := obsA.all(); len(got) != 2 || got[1].PlaneRole != string(operator.RoleMember) || got[1].Method != write {
		t.Fatalf("member refusal heard as %+v", got)
	}
}

// A premium method a plugin declared operator-only through MethodRoles is
// refused to a viewer even though its name reads like a read, and that
// refusal is offered too; the same read undeclared stays open and offers
// nothing.
func TestRoleGate_DeclaredOperatorOnlyRefusalIsOffered(t *testing.T) {
	idp := newIDP()
	const read = "/cambrian.premium.audit.AuditAdmin/QueryChain"
	viewer := login(t, idp, "viewer", "pw")
	run := func(roles operator.MethodRoles) (error, []domain.OperatorRefusal) {
		obs := &recordingRefusals{}
		_, err := operator.UnaryAuthInterceptor(idp, nil, roles, obs)(ctxWithToken(viewer), nil,
			&grpc.UnaryServerInfo{FullMethod: read}, func(context.Context, any) (any, error) { return nil, nil })
		return err, obs.all()
	}
	if err, got := run(nil); err != nil || len(got) != 0 {
		t.Fatalf("undeclared read: %v, offered %+v", err, got)
	}
	err, got := run(operator.MethodRoles{read: operator.MethodOperatorOnly})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("declared operator-only read: %v, want PermissionDenied", err)
	}
	if len(got) != 1 || got[0].Method != read || got[0].PlaneRole != string(operator.RoleViewer) {
		t.Fatalf("declared refusal heard as %+v", got)
	}
}

// The stream gate offers its refusals the same way; with no observer it
// refuses just the same.
func TestRoleGate_StreamRefusalIsOffered(t *testing.T) {
	idp := newIDP()
	const write = "/cambrian.OperatorConsole/SetToolGrant"
	viewer := login(t, idp, "viewer", "pw")
	obs := &recordingRefusals{}
	for _, s := range []grpc.StreamServerInterceptor{operator.StreamAuthInterceptor(idp, nil, nil, obs),
		operator.StreamAuthInterceptor(idp, nil, nil)} {
		err := s(nil, refusalStream{ctx: ctxWithToken(viewer)}, &grpc.StreamServerInfo{FullMethod: write},
			func(any, grpc.ServerStream) error { return nil })
		if status.Code(err) != codes.PermissionDenied {
			t.Fatalf("viewer stream write: %v, want PermissionDenied", err)
		}
	}
	if got := obs.all(); len(got) != 1 || got[0].Method != write {
		t.Fatalf("stream refusal heard as %+v", got)
	}
}

type refusalStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (f refusalStream) Context() context.Context { return f.ctx }
