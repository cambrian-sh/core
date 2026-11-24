package domain

import (
	"context"
	"errors"
	"sort"
	"strings"
	"testing"
	"time"
)

// leaveDispatched records key as a call an earlier kernel sent and never
// recorded an outcome for.
func leaveDispatched(t *testing.T, store *MemActionRecordStore, key, tool string) {
	t.Helper()
	ctx := context.Background()
	if _, _, err := store.Record(ctx, DurableAction{Key: key, Tool: tool, State: ActionStateApproved}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Advance(ctx, key, ActionStateDispatched, ActionUpdate{}); err != nil {
		t.Fatal(err)
	}
}

// leaveUnknown runs one call through c that is sent and gets no answer.
func leaveUnknown(t *testing.T, c *IdempotencyCache, key string) {
	t.Helper()
	_, found, finish := c.BeginAction(context.Background(), DurableAction{Key: key, Tool: "mcp:erp/post"})
	if found {
		t.Fatalf("%s: first call found a result", key)
	}
	msg := (&OutcomeUnknownError{Tool: "mcp:erp/post", Cause: context.DeadlineExceeded}).Error()
	finish(ToolCallResponse{Error: msg, OutcomeUnknown: true}, false)
}

// ENG-2822: a record a crash left in dispatched is outcome unknown — not run
// again, recorded as ambiguous. A subtask result record is resumed as before.
func TestIdempotency_CrashLeftDispatchedIsNotRunAgain(t *testing.T) {
	ctx := context.Background()
	store := NewMemActionRecordStore()
	leaveDispatched(t, store, "k-crash", "mcp:erp/post")
	leaveDispatched(t, store, "k-subtask", SubtaskToolName)

	c := NewDurableIdempotencyCache(time.Hour, store) // the kernel restarted
	got, found, finish := c.BeginAction(ctx, DurableAction{Key: "k-crash", Tool: "mcp:erp/post"})
	if !found || finish != nil || !got.OutcomeUnknown || !strings.Contains(got.Error, "no outcome was recorded") {
		t.Fatalf("crash-left dispatched call: %+v found=%v", got, found)
	}
	if rec, _ := store.Get(ctx, "k-crash"); rec.State != ActionStateAmbiguous || !outcomeUnknownText(rec.Error) {
		t.Fatalf("record %s %q, want ambiguous with an outcome-unknown error", rec.State, rec.Error)
	}
	// Asked again, in this kernel and in a fresh one: still not sent.
	for _, cc := range []*IdempotencyCache{c, NewDurableIdempotencyCache(time.Hour, store)} {
		if got, found, _ := cc.BeginAction(ctx, DurableAction{Key: "k-crash"}); !found || !got.OutcomeUnknown {
			t.Fatalf("second ask: %+v found=%v", got, found)
		}
	}

	_, found, finish = c.BeginAction(ctx, DurableAction{Key: "k-subtask", Tool: SubtaskToolName})
	if found || finish == nil {
		t.Fatal("a subtask result left dispatched must resume, not be held")
	}
	finish(ToolCallResponse{ResultJSON: []byte(`{"status":"done"}`)}, true)
}

func TestUnknownToolCalls_ListAndResolve(t *testing.T) {
	ctx := context.Background()
	store := NewMemActionRecordStore()
	c := NewDurableIdempotencyCache(time.Hour, store)
	for _, k := range []string{"k-done", "k-notdone", "k-retry"} {
		leaveUnknown(t, c, k)
	}
	leaveDispatched(t, store, "k-crash", "mcp:erp/post")
	leaveDispatched(t, store, "k-action", DeclaredActionToolPrefix+"erp.expedite/write")
	leaveDispatched(t, store, "k-subtask", SubtaskToolName)
	// A call the target answered with an error is a known failure, not listed.
	_, _, finish := c.BeginAction(ctx, DurableAction{Key: "k-known", Tool: "mcp:erp/post"})
	finish(ToolCallResponse{Error: "invalid params"}, false)

	since := time.Now().Add(time.Minute) // every record above predates this kernel
	u := NewUnknownToolCalls(store, since)
	if u == nil {
		t.Fatal("the in-memory store must offer the listing")
	}
	list, err := u.List(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, r := range list {
		keys = append(keys, r.Key)
	}
	sort.Strings(keys)
	if got := strings.Join(keys, ","); got != "k-crash,k-done,k-notdone,k-retry" {
		t.Fatalf("listed %s", got)
	}

	// took_effect: accepted, a retry is answered from the person's answer.
	rec, err := u.Resolve(ctx, "k-done", ActionResolveTookEffect, "the order shows in the ERP")
	if err != nil || rec.State != ActionStateAccepted {
		t.Fatalf("took_effect: %+v %v", rec, err)
	}
	got, found, _ := c.BeginAction(ctx, DurableAction{Key: "k-done"})
	if !found || got.Error != "" || got.OutcomeUnknown || !strings.Contains(string(got.ResultJSON), "the order shows in the ERP") {
		t.Fatalf("retry after took_effect: %+v found=%v", got, found)
	}

	// no_effect: failed, a retry is refused, in this kernel and after a restart.
	if rec, err = u.Resolve(ctx, "k-notdone", ActionResolveNoEffect, "nothing in the ERP; dropped"); err != nil || rec.State != ActionStateFailed {
		t.Fatalf("no_effect: %+v %v", rec, err)
	}
	for _, cc := range []*IdempotencyCache{c, NewDurableIdempotencyCache(time.Hour, store)} {
		got, found, finish := cc.BeginAction(ctx, DurableAction{Key: "k-notdone"})
		if !found || finish != nil || got.OutcomeUnknown || !strings.Contains(got.Error, NotDonePrefix) {
			t.Fatalf("retry after no_effect: %+v found=%v", got, found)
		}
	}

	// retry: reconciling, the next identical call is sent once more.
	if rec, err = u.Resolve(ctx, "k-retry", ActionResolveRetry, "nothing in the ERP; send it again"); err != nil || rec.State != ActionStateReconciling {
		t.Fatalf("retry: %+v %v", rec, err)
	}
	_, found, finish = c.BeginAction(ctx, DurableAction{Key: "k-retry"})
	if found || finish == nil {
		t.Fatal("after retry the call must be sent again")
	}
	if rec, _ := store.Get(ctx, "k-retry"); rec.State != ActionStateDispatched {
		t.Fatalf("re-sent record %s, want dispatched", rec.State)
	}
	finish(ToolCallResponse{ResultJSON: []byte(`"ok"`)}, true)

	// A crash-left dispatched record resolves straight from dispatched.
	if rec, err = u.Resolve(ctx, "k-crash", ActionResolveRetry, "send it again"); err != nil || rec.State != ActionStateReconciling {
		t.Fatalf("crash retry: %+v %v", rec, err)
	}

	// Refusals.
	if _, err := u.Resolve(ctx, "k-done", ActionResolveRetry, "again"); !errors.Is(err, ErrActionOutcomeKnown) {
		t.Fatalf("resolved twice: %v", err)
	}
	if _, err := u.Resolve(ctx, "k-action", ActionResolveTookEffect, "x"); !errors.Is(err, ErrActionOutcomeKnown) {
		t.Fatalf("declared action: %v", err)
	}
	if _, err := u.Resolve(ctx, "k-known", ActionResolveTookEffect, "x"); !errors.Is(err, ErrActionOutcomeKnown) {
		t.Fatalf("known failure: %v", err)
	}
	if _, err := u.Resolve(ctx, "nope", ActionResolveTookEffect, "x"); !errors.Is(err, ErrActionRecordNotFound) {
		t.Fatalf("unknown key: %v", err)
	}
	leaveUnknown(t, c, "k-more")
	if _, err := u.Resolve(ctx, "k-more", ActionResolveTookEffect, "  "); err == nil {
		t.Fatal("a reason is required")
	}
	if _, err := u.Resolve(ctx, "k-more", "maybe", "x"); err == nil {
		t.Fatal("an unknown action must be refused")
	}

	// A dispatched record written after this kernel started may be in flight.
	live := NewUnknownToolCalls(store, time.Now().Add(-time.Hour))
	leaveDispatched(t, store, "k-live", "mcp:erp/post")
	if _, err := live.Resolve(ctx, "k-live", ActionResolveTookEffect, "x"); !errors.Is(err, ErrActionMaybeInFlight) {
		t.Fatalf("in-flight: %v", err)
	}
	if l, _ := live.List(ctx, 0); len(l) != 1 || l[0].Key != "k-more" {
		t.Fatalf("a live dispatched record must not be listed: %+v", l)
	}

	var off *UnknownToolCalls
	if _, err := off.List(ctx, 0); !errors.Is(err, ErrUnknownCallsOff) {
		t.Fatalf("no store: %v", err)
	}
	if NewUnknownToolCalls(nil, since) != nil {
		t.Fatal("no store must build no resolver")
	}
}

// A store without its own clock takes the kernel start from the local one.
func TestKernelStartFor_LocalWithoutAStoreClock(t *testing.T) {
	local := time.Now()
	got, err := KernelStartFor(context.Background(), NewMemActionRecordStore(), local)
	if err != nil || !got.Equal(local) {
		t.Fatalf("got %v %v", got, err)
	}
}
