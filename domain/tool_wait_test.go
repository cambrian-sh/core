package domain

import (
	"context"
	"testing"
	"time"
)

func TestToolWaitFromContext(t *testing.T) {
	if _, ok := ToolWaitFromContext(context.Background()); ok {
		t.Fatal("no budget: may not block")
	}
	if _, ok := ToolWaitFromContext(WithToolWait(context.Background(), ToolWait{Until: time.Now().Add(-time.Second)})); ok {
		t.Fatal("a spent budget: may not block")
	}
	w, ok := ToolWaitFromContext(WithToolWait(context.Background(), ToolWait{Until: time.Now().Add(time.Minute)}))
	if !ok || w.Beat == nil {
		t.Fatalf("a live budget with a safe Beat: %+v %v", w, ok)
	}
	w.Beat()
}

// ENG-3550: a spent budget is told apart from none at all.
func TestToolWaitSpent(t *testing.T) {
	bg := context.Background()
	for _, c := range []struct {
		name string
		ctx  context.Context
		want bool
	}{
		{"no budget", bg, false},
		{"zero budget", WithToolWait(bg, ToolWait{}), false},
		{"budget left", WithToolWait(bg, ToolWait{Until: time.Now().Add(time.Minute)}), false},
		{"budget spent", WithToolWait(bg, ToolWait{Until: time.Now().Add(-time.Second)}), true},
	} {
		if got := ToolWaitSpent(c.ctx); got != c.want {
			t.Errorf("%s: spent %v, want %v", c.name, got, c.want)
		}
	}
}
