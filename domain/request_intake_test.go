package domain

import (
	"context"
	"errors"
	"strings"
	"testing"
)

type noteIntake struct {
	name, notice string
	err          error
	calls        *int
}

func (i noteIntake) Name() string { return i.name }
func (i noteIntake) OpenRequest(context.Context, RequestFacts) (RequestIntakeNote, error) {
	*i.calls++
	return RequestIntakeNote{Notice: i.notice}, i.err
}

// ENG-3271: the intakes run in order and their notices are joined; the first
// error stops the rest and names its intake; the empty list does nothing.
func TestRequestIntakes(t *testing.T) {
	n := 0
	note, err := RequestIntakes{noteIntake{name: "a", notice: "first", calls: &n}, nil, noteIntake{name: "b", notice: " ", calls: &n},
		noteIntake{name: "c", notice: "second", calls: &n}}.OpenRequest(context.Background(), RequestFacts{})
	if err != nil || note.Notice != "first\n\nsecond" || n != 3 {
		t.Fatalf("notices %q err %v calls %d", note.Notice, err, n)
	}
	n = 0
	_, err = RequestIntakes{noteIntake{name: "a", err: errors.New("db down"), calls: &n}, noteIntake{name: "b", calls: &n}}.OpenRequest(context.Background(), RequestFacts{})
	if err == nil || !strings.HasPrefix(err.Error(), "a: db down") || n != 1 {
		t.Fatalf("a failing intake must stop the rest and be named: %v calls %d", err, n)
	}
	if note, err := (RequestIntakes{}).OpenRequest(context.Background(), RequestFacts{}); err != nil || note.Notice != "" {
		t.Fatalf("the empty list: %q %v", note.Notice, err)
	}
}
