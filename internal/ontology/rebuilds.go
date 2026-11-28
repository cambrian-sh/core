package ontology

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/objects"
)

// Object-table rebuilds as a background job (ENG-1114, owner decision
// 2026-11-24: option b). Load and Apply record one job per stale table in the
// declarations transaction (objects.RecordRebuilds) and return; the walk
// (objects.Rebuild) recomputes the rows in place, batch by batch, with its
// cursor committed beside each batch, so a crash resumes it at the next boot.
// A later change of the same table resets the job and the walk replans (the
// last change wins). Reads that depend on rows not yet recomputed are refused
// (objects rebuild_job.go).
//
// Who walks: with WithBackgroundRebuilds, the Rebuilder's one goroutine
// (Start/Stop, the kernel's lifecycle); without it — database tools, tests —
// the same walk runs before Load and Apply return, as it always did.

// LoadOption configures Load.
type LoadOption func(*Ontology)

// WithAnnotationLimits sets the limits an applied change's annotations are
// checked against (ADR-0187 D1; execution.ontology). Without it the defaults
// apply.
func WithAnnotationLimits(l domain.AnnotationLimits) LoadOption {
	return func(o *Ontology) { o.annotations = l.WithDefaults() }
}

// WithBackgroundRebuilds makes stale object tables rebuild on the Rebuilder
// (Ontology.Rebuilds) instead of before Load and Apply return. The kernel
// boot passes it and runs the Rebuilder as a lifecycle.
func WithBackgroundRebuilds() LoadOption {
	return func(o *Ontology) { o.jobs = newRebuilder(o) }
}

// rebuildPending walks every pending job whose target is this generation's
// table, until none is left that it can walk. A job a later change
// superseded is planned again from the current generation.
func (o *Ontology) rebuildPending(ctx context.Context) error {
	for {
		jobs, err := objects.PendingRebuilds(ctx, o.pool)
		if err != nil {
			return fmt.Errorf("objects: pending rebuilds: %w", err)
		}
		plan := map[string]objects.Table{}
		for _, t := range objects.PlanTables(o.cur.Load().snapshots()) {
			plan[t.Name] = t
		}
		walked := false
		for _, j := range jobs {
			t, ok := plan[j.Table]
			if !ok || t.Hash != j.TargetHash {
				// Recorded under declarations this process has not loaded
				// (another process changed them): that process walks it, or
				// the next boot replans it.
				continue
			}
			start := time.Now()
			n, err := objects.Rebuild(ctx, o.pool, o, t)
			if errors.Is(err, objects.ErrRebuildSuperseded) {
				slog.InfoContext(ctx, "objects: table rebuild superseded by a later change; replanning", "table", t.Name)
				walked = true
				continue
			}
			if err != nil {
				if rerr := objects.RecordRebuildError(context.WithoutCancel(ctx), o.pool, t, err.Error()); rerr != nil {
					slog.WarnContext(ctx, "objects: recording a rebuild failure failed", "table", t.Name, "error", rerr)
				}
				return err
			}
			slog.InfoContext(ctx, "objects: table rebuilt from history", "table", t.Name, "entities", n,
				"duration_ms", time.Since(start).Milliseconds())
			walked = true
		}
		if !walked {
			return nil
		}
	}
}

// afterDeclarations runs the rebuilds a declarations change recorded: on the
// Rebuilder when there is one, else here.
func (o *Ontology) afterDeclarations(ctx context.Context) error {
	if o.jobs != nil {
		o.jobs.kick()
		return nil
	}
	return o.rebuildPending(ctx)
}

// Rebuilds is the background rebuild job, nil unless Load was given
// WithBackgroundRebuilds.
func (o *Ontology) Rebuilds() *Rebuilder { return o.jobs }

// WaitForRebuilds implements domain.OntologyRebuilds: it returns when no
// object-table rebuild is pending, with a pending job's recorded failure, or
// with ctx's error.
func (o *Ontology) WaitForRebuilds(ctx context.Context) error {
	if o.jobs != nil {
		o.jobs.kick()
	}
	t := time.NewTicker(rebuildWaitPoll)
	defer t.Stop()
	for {
		jobs, err := objects.PendingRebuilds(ctx, o.pool)
		if err != nil {
			return fmt.Errorf("objects: pending rebuilds: %w", err)
		}
		if len(jobs) == 0 {
			return nil
		}
		for _, j := range jobs {
			if j.LastError != "" {
				return fmt.Errorf("objects: rebuilding %s failed (retried in the background): %s", j.Table, j.LastError)
			}
		}
		if o.jobs == nil {
			// Nothing walks in the background here: walk now.
			if err := o.rebuildPending(ctx); err != nil {
				return err
			}
			continue
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

// rebuildWaitPoll is how often WaitForRebuilds looks at the jobs.
const rebuildWaitPoll = 50 * time.Millisecond

var _ domain.OntologyRebuilds = (*Ontology)(nil)

// Rebuilder is the one goroutine that walks pending object-table rebuilds
// (AGENTS.md §3.3: one owner, Start/Stop). It walks once at Start (resuming
// what a stopped kernel left), on every kick (a declarations change), and
// again after rebuildRetry while a walk keeps failing.
type Rebuilder struct {
	o      *Ontology
	kickCh chan struct{}
	stopCh chan struct{}
	done   chan struct{}

	startOnce, stopOnce sync.Once
	mu                  sync.Mutex
	started             bool
}

// rebuildRetry is how long the Rebuilder waits after a failed walk.
const rebuildRetry = 30 * time.Second

func newRebuilder(o *Ontology) *Rebuilder {
	return &Rebuilder{o: o, kickCh: make(chan struct{}, 1), stopCh: make(chan struct{}), done: make(chan struct{})}
}

// kick asks for a walk; a pending kick absorbs it.
func (r *Rebuilder) kick() {
	select {
	case r.kickCh <- struct{}{}:
	default:
	}
}

// Start runs the loop until Stop or ctx ends. Idempotent.
func (r *Rebuilder) Start(ctx context.Context) {
	r.startOnce.Do(func() {
		r.mu.Lock()
		r.started = true
		r.mu.Unlock()
		ctx, cancel := context.WithCancel(ctx)
		go func() {
			defer close(r.done)
			defer cancel()
			go func() { // Stop cancels an in-flight walk
				select {
				case <-r.stopCh:
					cancel()
				case <-ctx.Done():
				}
			}()
			r.kick() // resume at start
			var retry <-chan time.Time
			for {
				select {
				case <-ctx.Done():
					return
				case <-r.kickCh:
				case <-retry:
				}
				retry = nil
				if err := r.o.rebuildPending(ctx); err != nil && ctx.Err() == nil {
					slog.Warn("objects: background table rebuild failed; retrying", "error", err, "retry_in", rebuildRetry)
					retry = time.After(rebuildRetry)
				}
			}
		}()
	})
}

// Stop ends the loop and waits for it; an in-flight walk stops after its
// current batch rolls back (its cursor holds the last committed one).
// Idempotent; safe without Start.
func (r *Rebuilder) Stop() {
	r.stopOnce.Do(func() {
		close(r.stopCh)
		r.mu.Lock()
		started := r.started
		r.mu.Unlock()
		if started {
			<-r.done
		}
	})
}

// changedProperties names, per stale table, the properties a declarations
// change from prev to next may have made stale: a property added, removed or
// re-declared in any namespace's spec of the kind. Everything
// (objects.AllProperties) when the table is new, the kind's own fields
// changed (strict/open, prefix, authority and the rest), or the fingerprint
// changed without a spec change (a row-format bump).
func changedProperties(prev, next *state, stale []objects.Table) map[string][]string {
	out := map[string][]string{}
	for _, t := range stale {
		out[t.Name] = changedOf(prev, next, t.Kind)
	}
	return out
}

func changedOf(prev, next *state, kind string) []string {
	all := []string{objects.AllProperties}
	old := kindSpecs(prev, kind)
	if len(old) == 0 {
		return all
	}
	props := map[string]bool{}
	for ns, nspec := range kindSpecs(next, kind) {
		ospec, ok := old[ns]
		if !ok {
			ospec, ok = old[domain.OntologyBaseNamespace]
		}
		if !ok || !ospec.Table {
			return all
		}
		if specFields(ospec) != specFields(nspec) {
			return all
		}
		for p, nv := range nspec.Predicates {
			if ov, ok := ospec.Predicates[p]; !ok || jsonOf(ov) != jsonOf(nv) {
				props[p] = true
			}
		}
		for p := range ospec.Predicates {
			if _, ok := nspec.Predicates[p]; !ok {
				props[p] = true
			}
		}
	}
	if len(props) == 0 {
		return all // the fingerprint changed, no spec did: the row format
	}
	outp := make([]string, 0, len(props))
	for p := range props {
		outp = append(outp, p)
	}
	slices.Sort(outp)
	return outp
}

// kindSpecs is kind's spec in every snapshot of st that declares it, by
// namespace (the base under domain.OntologyBaseNamespace).
func kindSpecs(st *state, kind string) map[string]domain.KindSpec {
	out := map[string]domain.KindSpec{}
	for _, snap := range st.snapshots() {
		if spec, ok := snap.Kinds.Spec(kind); ok {
			out[snap.Namespace] = spec
		}
	}
	return out
}

// specFields is a kind spec without its predicates, as comparable text.
func specFields(k domain.KindSpec) string {
	k.Predicates = nil
	return jsonOf(k)
}

func jsonOf(v any) string {
	raw, _ := json.Marshal(v) // declarations always marshal
	return string(raw)
}
