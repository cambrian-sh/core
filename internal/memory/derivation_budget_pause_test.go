package memory

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// budgetRefusal is a spend budget's refusal as the meter reports it: it matches
// domain.ErrSpendBudget and says when the budget's period ends.
type budgetRefusal struct{ resetAt time.Time }

func (r budgetRefusal) Error() string {
	return fmt.Sprintf("llm spend budget reached: system:kernel day; resets %s", r.resetAt.Format(time.RFC3339Nano))
}
func (r budgetRefusal) Is(target error) bool     { return target == domain.ErrSpendBudget }
func (r budgetRefusal) BudgetResetAt() time.Time { return r.resetAt }

// CAMBR-FT123 (owner decision CAMBR-QN43): a fact job whose model call a spend
// budget refuses waits instead of failing. No attempt is counted, it is due when
// the budget's period ends, nothing runs it before then, and when the period
// turns the recovery pass runs it once and it completes.
//
// Scenario: ENGINE-REQ-36 Paused work resumes in the next period
func TestDerivationJournal_BudgetRefusalPausesUntilThePeriodTurns(t *testing.T) {
	sub := newMemSubstrate()
	inner := windowGen()
	resetAt := time.Now().Add(400 * time.Millisecond) // the end of the budget's period
	var served atomic.Int32
	gen := &scriptedGen{answer: func(p string) (string, error) {
		if time.Now().Before(resetAt) {
			return "", budgetRefusal{resetAt: resetAt}
		}
		served.Add(1)
		return inner.answer(p)
	}}
	e := newTestExtractor(gen, sub, FactExtractorConfig{MaxPromptChars: 1})
	e.Start(context.Background())
	t.Cleanup(e.Stop)
	docs := journalChunks()
	fj := newFakeJournal()
	d := NewDerivationJournaler(fj, journalReader(docs), e, nil, DerivationJournalConfig{RetryBase: time.Millisecond, RetryMax: time.Millisecond, MaxAttempts: 1})
	d.since = time.Now()

	ctx := ingestCtx()
	sub2 := d.recordIngest(ctx, "doc-j", currentDigest, []string{"j-0", "j-1"}, evt(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)), true, true)
	e.enqueue(ctx, "doc-j", evt(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)), ptrs(docs), false, sub2.hook(domain.DerivationFacts))
	eventually(t, "the refused job to pause", func() bool { r, _ := fj.row(domain.DerivationFacts, "doc-j"); return r.paused })

	// MaxAttempts is 1: had the refusal counted as a failed attempt, the job would be dead.
	r, _ := fj.row(domain.DerivationFacts, "doc-j")
	if r.attempts != 0 || r.dead || !r.next.Equal(resetAt) || r.lastError == "" {
		t.Fatalf("paused row = %+v: want no attempt, alive, due at the period's end %v, with the cause", r, resetAt)
	}
	b, _ := fj.DerivationBacklog(context.Background())
	if b[domain.DerivationFacts].Paused != 1 {
		t.Fatalf("backlog = %+v: want one paused fact job", b)
	}
	if n := d.RecoverOnce(context.Background()); n != 0 {
		t.Fatalf("re-fed %d before the period turned", n)
	}

	time.Sleep(time.Until(resetAt) + 20*time.Millisecond) // the period turns
	if n := d.RecoverOnce(context.Background()); n != 1 {
		t.Fatalf("re-fed %d after the period turned, want 1", n)
	}
	eventually(t, "the resumed job completes", func() bool { _, ok := fj.row(domain.DerivationFacts, "doc-j"); return !ok })
	if _, ok := sub.byValue("passage 0"); !ok {
		t.Fatal("the resumed job stored no fact")
	}
	if n := d.RecoverOnce(context.Background()); n != 0 || served.Load() != 2 {
		t.Fatalf("after completion: re-fed %d, model calls served %d; want 0 and one per window (2)", n, served.Load())
	}
	if st := d.Stats(); st.Paused != 1 || st.Failed != 0 || st.Died != 0 || st.Completed != 1 {
		t.Fatalf("stats = %+v: want one pause, no failure, one completion", st)
	}
}

// A refusal that names no period end (the spend could not be read) still waits
// without counting an attempt, and is due again after the retry base.
func TestDerivationJournal_BudgetRefusalWithoutAResetTimeWaitsTheRetryBase(t *testing.T) {
	sub := newMemSubstrate()
	gen := &scriptedGen{answer: func(string) (string, error) {
		return "", fmt.Errorf("spend unreadable: %w", domain.ErrSpendBudget)
	}}
	e := newTestExtractor(gen, sub, FactExtractorConfig{MaxPromptChars: 1})
	e.Start(context.Background())
	t.Cleanup(e.Stop)
	docs := journalChunks()
	fj := newFakeJournal()
	d := NewDerivationJournaler(fj, journalReader(docs), e, nil, DerivationJournalConfig{RetryBase: time.Minute, RetryMax: time.Hour, MaxAttempts: 1})
	ctx := ingestCtx()
	before := time.Now()
	sub2 := d.recordIngest(ctx, "doc-j", currentDigest, []string{"j-0", "j-1"}, evt(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)), true, true)
	e.enqueue(ctx, "doc-j", evt(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)), ptrs(docs), false, sub2.hook(domain.DerivationFacts))
	eventually(t, "the refused job to pause", func() bool { r, _ := fj.row(domain.DerivationFacts, "doc-j"); return r.paused })
	r, _ := fj.row(domain.DerivationFacts, "doc-j")
	if r.attempts != 0 || r.dead || r.next.Before(before.Add(time.Minute)) || r.next.After(time.Now().Add(time.Minute)) {
		t.Fatalf("paused row = %+v: want no attempt, alive, due after the retry base", r)
	}
}

// An operator who raises the limit wakes every paused job at once
// (owner decision CAMBR-QN49).
func TestDerivationJournal_ResumePausedMakesPausedJobsDue(t *testing.T) {
	fj := newFakeJournal()
	docs := journalChunks()
	e := newTestExtractor(&scriptedGen{answer: func(string) (string, error) { return "", nil }}, newMemSubstrate(), FactExtractorConfig{})
	d := NewDerivationJournaler(fj, journalReader(docs), e, nil, DerivationJournalConfig{})
	d.since = time.Now()
	ctx := ingestCtx()
	_ = d.recordIngest(ctx, "doc-j", currentDigest, []string{"j-0", "j-1"}, evt(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)), true, true)
	k := domain.DerivationKey{Kind: domain.DerivationFacts, DocumentID: "doc-j", ContentDigest: currentDigest}
	d.clearInflight(k)
	if err := fj.PauseDerivation(ctx, k, time.Now().Add(time.Hour), "budget"); err != nil {
		t.Fatal(err)
	}
	if n := d.RecoverOnce(context.Background()); n != 0 {
		t.Fatalf("re-fed %d while paused", n)
	}
	d.ResumePaused(context.Background())
	if r, _ := fj.row(domain.DerivationFacts, "doc-j"); r.next.After(time.Now()) {
		t.Fatalf("row = %+v: ResumePaused left the job waiting", r)
	}
	if n := d.RecoverOnce(context.Background()); n != 1 {
		t.Fatalf("re-fed %d after the resume, want 1", n)
	}
}
