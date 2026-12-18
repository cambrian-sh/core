package domain

import (
	"context"
	"testing"
)

type stubDocRouter struct {
	handled bool
	calls   int
}

func (s *stubDocRouter) RouteDocument(ctx context.Context, doc ExternalDocument, ingest DocumentIngestFunc) (bool, bool) {
	s.calls++
	if !s.handled {
		return false, false
	}
	return true, ingest(ctx, doc)
}

// CAMBR-DF79: a document enters exactly one head, and only the head ingests it.
func TestRouteDocumentThroughHead_OneHeadOneIngest(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		router DocumentRouter
		head   *stubDocRouter
	}{
		{"graph head handles", nil, &stubDocRouter{handled: true}},
		{"graph head says not mine", nil, &stubDocRouter{}},
		{"no graph head", nil, nil},
	} {
		router := tc.router
		if tc.head != nil {
			router = tc.head
		}
		ingests := 0
		ok := RouteDocumentThroughHead(context.Background(), router, ExternalDocument{SourceURI: "d"},
			func(context.Context, ExternalDocument) bool { ingests++; return true })
		if !ok || ingests != 1 {
			t.Fatalf("%s: accepted=%v ingests=%d, want one ingest", tc.name, ok, ingests)
		}
		if tc.head != nil && tc.head.calls != 1 {
			t.Fatalf("%s: graph head asked %d times", tc.name, tc.head.calls)
		}
	}
}

// A full queue is reported, and a head with no ingest function accepts nothing.
func TestFixedDocumentHead_ReportsRefusal(t *testing.T) {
	t.Parallel()
	if RouteDocumentThroughHead(context.Background(), nil, ExternalDocument{},
		func(context.Context, ExternalDocument) bool { return false }) {
		t.Fatal("a refused ingest must not report accepted")
	}
	if h, ok := (FixedDocumentHead{}).RouteDocument(context.Background(), ExternalDocument{}, nil); !h || ok {
		t.Fatalf("no ingest function: handled=%v accepted=%v", h, ok)
	}
}
