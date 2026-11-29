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
