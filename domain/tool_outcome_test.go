package domain

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// ENG-812: a call sent with no answer is not run again by a retry of the same
// key; a call the target answered with an error still is (ADR-0169 D5).
func TestIdempotency_OutcomeUnknownIsNotRunAgain(t *testing.T) {
	ctx := context.Background()
	unknown := (&OutcomeUnknownError{Tool: "mcp:erp/post", Cause: context.DeadlineExceeded}).Error()
	if !errors.Is(&OutcomeUnknownError{Cause: context.DeadlineExceeded}, ErrOutcomeUnknown) ||
		!errors.Is(&OutcomeUnknownError{Cause: context.DeadlineExceeded}, context.DeadlineExceeded) {
		t.Fatal("OutcomeUnknownError must match ErrOutcomeUnknown and its cause")
	}

	for _, durable := range []bool{false, true} {
		var store *MemActionRecordStore
		c := NewIdempotencyCache(time.Hour)
		if durable {
			store = NewMemActionRecordStore()
			c = NewDurableIdempotencyCache(time.Hour, store)
		}
		_, found, finish := c.BeginAction(ctx, DurableAction{Key: "k-unknown", Tool: "mcp:erp/post"})
		if found {
			t.Fatal("first call found a result")
		}
		finish(ToolCallResponse{Error: unknown, OutcomeUnknown: true}, false)
		got, found, finish := c.BeginAction(ctx, DurableAction{Key: "k-unknown"})
		if !found || finish != nil || !got.OutcomeUnknown || !strings.Contains(got.Error, "not sent again") {
			t.Fatalf("durable=%v: retry of an unknown outcome: %+v found=%v", durable, got, found)
		}
		if durable {
			// A fresh cache (a restart) reads the record and still does not run it.
			got, found, _ = NewDurableIdempotencyCache(time.Hour, store).BeginAction(ctx, DurableAction{Key: "k-unknown"})
			if !found || !got.OutcomeUnknown {
				t.Fatalf("after restart: %+v found=%v", got, found)
			}
			if rec, _ := store.Get(ctx, "k-unknown"); rec.State != ActionStateAmbiguous {
				t.Fatalf("record %s, want ambiguous", rec.State)
			}
		}

		// A known failure is retried as before.
		_, _, finish = c.BeginAction(ctx, DurableAction{Key: "k-failed"})
		finish(ToolCallResponse{Error: "mcp call \"post\": invalid params"}, false)
		_, found, finish = c.BeginAction(ctx, DurableAction{Key: "k-failed"})
		if found || finish == nil {
			t.Fatalf("durable=%v: a known failure was not retried", durable)
		}
		finish(ToolCallResponse{ResultJSON: []byte(`"ok"`)}, true)
	}
}

// Every MCP call carries a key; a non-MCP call outside any kernel identity
// does not get one invented (its handler has no wire to carry it).
func TestNewCallKey_RandomPerDispatch(t *testing.T) {
	a, b := newCallKey(), newCallKey()
	if !strings.HasPrefix(a, "call:") || a == b || len(a) != len("call:")+32 {
		t.Fatalf("keys %q %q", a, b)
	}
	if r := NotRunAgainResponse("boom"); !strings.HasPrefix(r.Error, OutcomeUnknownPrefix) || !r.OutcomeUnknown {
		t.Fatalf("NotRunAgainResponse: %+v", r)
	}
}
