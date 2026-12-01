package objects

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/authz/sqlfence"
)

// History reads (ADR-0161 D6): the candidates of a set of (entity, T) pairs in
// one history view, every candidate fenced IN the statement that reads it, so a
// row the reader may not see never reaches Current — exactly as if it did not
// exist (A1). One statement per candidate family per chunk of pairs: the point
// read (GetObjectAsOf), the as-of list and the batched read are the same code
// over one pair or many.
//
// Views, rendered by viewPredicate over a typed row aliased a and a T
// expression t (the pair's p.t):
//
//	observed       a.created_at <= t AND learned(a) <= t AND no retirement
//	               interval of a's identity covers t (NotRetiredAt)
//	reconstructed  learned(a) <= t AND a's identity is not retired as
//	               'superseded' now AND no 'source_deleted' interval covers t,
//	               a deletion counting from its tombstone's learned time (the
//	               reconciler names the tombstone evidence in retired_by;
//	               another retirer's entry counts from its own time)
//	current ("")   NotRetired (the object tables' rule; series of GetObject)
//
// Every history view but the known view's admit option (which counts a row
// "whatever T", D6 revision 7) also requires a.occurred_at <= t (eventBound): a row
// whose event time is after T did not hold at T, however early it was
// learned or recorded — a scheduled change known in advance. Without it such
// a row won on event time, and the dataset builder, which may only use a
// value whose event time and known-at are both by its cutoff (ADR-0165 D1),
// had to drop it and lost the older value valid at T (ENG-2642).
//
// learned(a) is COALESCE(a.learned_at, a.created_at): a pre-migration row whose
// receipt time is unknown (D11: never guessed) counts as learned no later than
// it was applied — the only bound history gives — so an as-of read never shows
// it before it was written.

// viewCurrent is the internal current view (T = now, the object tables' rule).
const viewCurrent = ""

func learnedExpr(a string) string { return "COALESCE(" + a + ".learned_at, " + a + ".created_at)" }

// viewPredicate renders the history view on the typed row aliased a at the T
// expression t, as " AND …": its admission part and its retirement part.
func viewPredicate(a, t, view string) string {
	return viewAdmission(a, t, view) + viewRetirement(a, t, view)
}

// viewAdmission is the view's part that reads only a's own columns (event,
// learned, recorded and known-at bounds), as " AND …" or "".
func viewAdmission(a, t, view string) string {
	switch viewBase(view) {
	case domain.ObjectViewObserved:
		return eventBound(a, t) + " AND " + a + ".created_at <= " + t + " AND " + learnedExpr(a) + " <= " + t
	case domain.ObjectViewReconstructed:
		return eventBound(a, t) + " AND " + learnedExpr(a) + " <= " + t
	case viewKnownExclude, viewKnownEstimate, viewKnownHistory:
		return eventBound(a, t) + " AND " + knownCountsFrom(a, view) + " <= " + t
	case viewKnownAdmit: // "counts whatever T" (D6 revision 7): no event-time bound either
		return " AND " + knownCountsFrom(a, view) + " <= " + t
	default:
		return ""
	}
}

// viewRetirement is the view's retirement part, as " AND …": the probes of
// typed_row_retirements and its log by a's identity (namespace_id, base_ref,
// mapping_revision, source_revision_key, source_revision — RetirementMatches
// reads nothing else of a, so a may be any relation exposing those columns).
func viewRetirement(a, t, view string) string {
	switch viewBase(view) {
	case domain.ObjectViewObserved:
		return " AND (" + neverRetired(a) + " OR TRUE" + NotRetiredAt(a, t) + ")"
	case domain.ObjectViewReconstructed, viewKnownExclude, viewKnownEstimate, viewKnownAdmit, viewKnownHistory:
		return currentRevisionRetirements(a, t)
	default:
		return NotRetired(a)
	}
}

// eventBound renders "the typed row aliased a happened by t" (an observation's
// or event's occurred_at), the event-time half of every history view.
func eventBound(a, t string) string { return " AND " + a + ".occurred_at <= " + t }

// currentRevisionRetirements is the retirement part of the reconstructed and
// known views: a's identity is not retired as 'superseded' now, and no
// 'source_deleted' interval covers t, a deletion counting from its
// tombstone's learned time. In the known view that is the tombstone's
// known-at too: an evidence row carries no recording time of its own
// (ADR-0161 D6 revision 7, "a source_deleted retirement applies when its
// tombstone's known-at ≤ T").
func currentRevisionRetirements(a, t string) string {
	return ` AND NOT EXISTS (SELECT 1 FROM typed_row_retirements rt
			WHERE ` + RetirementMatches("rt", a) + `
			  AND rt.reinstated_at IS NULL AND rt.reason = '` + domain.RetireSuperseded + `')
		  AND (` + neverRetired(a) + ` OR NOT EXISTS (SELECT 1 FROM (SELECT rl.kind, rl.reason FROM typed_row_retirement_log rl
			LEFT JOIN evidence tomb ON rl.kind = 'retire' AND rl.reason = '` + domain.RetireSourceDeleted + `' AND tomb.id = evidence_id_key(rl.retired_by)
			WHERE ` + RetirementMatches("rl", a) + `
			  AND COALESCE(tomb.ingested_at, rl.at) <= ` + t + `
			ORDER BY COALESCE(tomb.ingested_at, rl.at) DESC, rl.id DESC LIMIT 1) last_rl
			WHERE last_rl.kind = 'retire' AND last_rl.reason = '` + domain.RetireSourceDeleted + `'))`
}

// The known view (ADR-0161 D6 revision 7) as internal history views: the
// public view "known" with its `unrecorded` option folded in, so every
// history read that takes a view takes the option with it.
const (
	viewKnownExclude  = domain.ObjectViewKnown
	viewKnownEstimate = domain.ObjectViewKnown + ":" + domain.ObjectUnrecordedEstimate
	viewKnownAdmit    = domain.ObjectViewKnown + ":" + domain.ObjectUnrecordedAdmit
	viewKnownHistory  = domain.ObjectViewKnown + ":" + domain.ObjectUnrecordedHistory
)

// historyView validates a public (view, unrecorded) pair and returns the
// internal history view.
func historyView(view, unrecorded string) (string, error) {
	switch view {
	case domain.ObjectViewObserved, domain.ObjectViewReconstructed:
		if unrecorded != "" {
			return "", invalid("unrecorded %q applies to the %q view only", unrecorded, domain.ObjectViewKnown)
		}
		return view, nil
	case domain.ObjectViewKnown:
		switch unrecorded {
		case "", domain.ObjectUnrecordedExclude:
			return viewKnownExclude, nil
		case domain.ObjectUnrecordedEstimate:
			return viewKnownEstimate, nil
		case domain.ObjectUnrecordedAdmit:
			return viewKnownAdmit, nil
		case domain.ObjectUnrecordedHistory:
			return viewKnownHistory, nil
		}
		return "", invalid("unrecorded %q is not %q, %q, %q or %q", unrecorded,
			domain.ObjectUnrecordedExclude, domain.ObjectUnrecordedEstimate, domain.ObjectUnrecordedAdmit, domain.ObjectUnrecordedHistory)
	}
	return "", invalid("view %q is not %q, %q or %q", view, domain.ObjectViewObserved, domain.ObjectViewReconstructed, domain.ObjectViewKnown)
}

// publicView splits an internal history view into the answer's view and
// unrecorded option ("" outside the known view).
func publicView(view string) (string, string) {
	switch viewBase(view) {
	case viewKnownExclude:
		return domain.ObjectViewKnown, domain.ObjectUnrecordedExclude
	case viewKnownEstimate:
		return domain.ObjectViewKnown, domain.ObjectUnrecordedEstimate
	case viewKnownAdmit:
		return domain.ObjectViewKnown, domain.ObjectUnrecordedAdmit
	case viewKnownHistory:
		return domain.ObjectViewKnown, domain.ObjectUnrecordedHistory
	}
	return view, ""
}

func isKnownView(view string) bool {
	v := viewBase(view)
	return v == viewKnownExclude || v == viewKnownEstimate || v == viewKnownAdmit || v == viewKnownHistory
}

// The estimate option's availability delays (ADR-0165 D1; owner decision
// 2026-11-22 on ENG-2677, option a) are folded into the internal history
// view like the unrecorded option itself: viewKnownEstimate, then
// estimateDelaySep, then the canonical delay table. Every history read that
// takes a view so takes the delays with it, and the batch page token (bound
// to the request) binds them too. viewBase strips the table where only the
// view matters; viewDelays reads it back.
const estimateDelaySep = "|delays="

// delayEntry is one canonical delay: source, property ("" = every property
// of the source) and the delay in whole microseconds (Postgres' precision, so
// the SQL and knownOf apply the same value).
type delayEntry struct {
	S  string `json:"s"`
	P  string `json:"p"`
	US int64  `json:"us"`
}

// historyViewWithDelays is historyView with the estimate option's declared
// availability delays: validated, sorted and folded into the view.
func historyViewWithDelays(view, unrecorded string, delays []domain.ObjectAvailabilityDelay) (string, error) {
	v, err := historyView(view, unrecorded)
	if err != nil || len(delays) == 0 {
		return v, err
	}
	if v != viewKnownEstimate && v != viewKnownHistory {
		return "", invalid("availability_delays apply to the %q view's %q and %q options only", domain.ObjectViewKnown,
			domain.ObjectUnrecordedEstimate, domain.ObjectUnrecordedHistory)
	}
	if len(delays) > domain.ObjectsBatchMaxDelays {
		return "", invalid("availability_delays: %d entries, at most %d", len(delays), domain.ObjectsBatchMaxDelays)
	}
	es := make([]delayEntry, 0, len(delays))
	seen := map[[2]string]bool{}
	for i, d := range delays {
		if d.Delay < 0 {
			return "", invalid("availability_delays[%d]: the delay must not be negative", i)
		}
		if strings.ContainsRune(d.Source, 0) || strings.ContainsRune(d.Property, 0) {
			return "", invalid("availability_delays[%d]: source and property must not contain NUL", i)
		}
		k := [2]string{d.Source, d.Property}
		if seen[k] {
			return "", invalid("availability_delays[%d]: (%q, %q) is declared twice", i, d.Source, d.Property)
		}
		seen[k] = true
		es = append(es, delayEntry{S: d.Source, P: d.Property, US: d.Delay.Microseconds()})
	}
	slices.SortFunc(es, func(a, b delayEntry) int {
		if c := strings.Compare(a.S, b.S); c != 0 {
			return c
		}
		return strings.Compare(a.P, b.P)
	})
	raw, _ := json.Marshal(es) // plain data; always marshals
	return v + estimateDelaySep + string(raw), nil
}

// viewBase is the history view without its delay table.
func viewBase(view string) string {
	if i := strings.Index(view, estimateDelaySep); i >= 0 {
		return view[:i]
	}
	return view
}

// viewDelays reads the delay table folded into view (nil = none). The table
// is written only by historyViewWithDelays, so it always parses.
func viewDelays(view string) []delayEntry {
	i := strings.Index(view, estimateDelaySep)
	if i < 0 {
		return nil
	}
	var es []delayEntry
	if err := json.Unmarshal([]byte(view[i+len(estimateDelaySep):]), &es); err != nil {
		return nil
	}
	return es
}

// delayOf is the delay of (source, property) in es: the property's own
// entry, else the source's (property ""), else none.
func delayOf(es []delayEntry, source, property string) time.Duration {
	var src time.Duration
	for _, e := range es {
		if e.S != source {
			continue
		}
		if e.P == property {
			return time.Duration(e.US) * time.Microsecond
		}
		if e.P == "" {
			src = time.Duration(e.US) * time.Microsecond
		}
	}
	return src
}

// eventAlias is the alias the history reads give the events table: an event
// carries no property, and declared availability delays are for property
// values (ADR-0165 D1), so events are never delayed.
const eventAlias = "ev"

// delayedEventTime renders the event time of the observation row aliased a
// plus its declared availability delay, by delayOf's rule: a (source,
// property) entry first, then the source's entry, else none. The source is
// the row's logical_source (the evidence's source_id, migration 0092); a row
// without one matches the "" source.
func delayedEventTime(a string, es []delayEntry) string {
	if len(es) == 0 || a == eventAlias {
		return a + ".occurred_at"
	}
	src := "COALESCE(" + a + ".logical_source, '')"
	var b strings.Builder
	b.WriteString("(" + a + ".occurred_at + CASE")
	for _, e := range es { // property entries first: they win over the source's
		if e.P != "" {
			b.WriteString(" WHEN " + src + " = " + sqlText(e.S) + " AND " + a + ".predicate = " + sqlText(e.P) +
				" THEN interval '" + strconv.FormatInt(e.US, 10) + " microseconds'")
		}
	}
	for _, e := range es {
		if e.P == "" {
			b.WriteString(" WHEN " + src + " = " + sqlText(e.S) + " THEN interval '" + strconv.FormatInt(e.US, 10) + " microseconds'")
		}
	}
	b.WriteString(" ELSE interval '0' END)")
	return b.String()
}

// sqlText renders s as a SQL string literal (standard_conforming_strings:
// only the quote is special; NUL is refused by historyViewWithDelays).
func sqlText(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// historyLoadExpr renders "the typed row aliased a came from a declared
// history load": its evidence row's history_load (migration 0095, ADR-0192
// D2). A row whose evidence is gone is not one.
func historyLoadExpr(a string) string {
	return "COALESCE((SELECT hlev.history_load FROM evidence hlev WHERE hlev.id = " + a + ".evidence_id), FALSE)"
}

// knownCountsFrom renders the time the typed row aliased a counts from in a
// known view: its recording time when it has one, else — by the option —
// its learned time (exclude), its event time (plus its declared availability
// delay) but never later than its learned time (estimate), or always (admit).
func knownCountsFrom(a, view string) string {
	rec := a + ".source_recorded_at"
	switch viewBase(view) {
	case viewKnownEstimate:
		return "COALESCE(" + rec + ", LEAST(" + delayedEventTime(a, viewDelays(view)) + ", " + learnedExpr(a) + "))"
	case viewKnownHistory:
		// ADR-0192 D3: only a row of a declared history load (its evidence
		// says so, migration 0095) is dated by its event time; a live row
		// keeps its learned time, the strict rule.
		return "COALESCE(" + rec + ", CASE WHEN " + historyLoadExpr(a) + " THEN LEAST(" + delayedEventTime(a, viewDelays(view)) + ", " +
			learnedExpr(a) + ") ELSE " + learnedExpr(a) + " END)"
	case viewKnownAdmit:
		return "COALESCE(" + rec + ", '-infinity'::timestamptz)"
	}
	return "COALESCE(" + rec + ", " + learnedExpr(a) + ")"
}

// knownAtExpr renders the known_at a counted row aliased a reports at the T
// expression t: its recording time, else its learned time when that is by T,
// else (estimate) its event time capped by the learned time, else (admit)
// its learned time. The freshness clock of a known view (D9) measures from it.
func knownAtExpr(a, t, view string) string {
	learned := learnedExpr(a)
	fallback := learned
	if v := viewBase(view); v == viewKnownEstimate || v == viewKnownHistory {
		fallback = "CASE WHEN " + learned + " <= " + t + " THEN " + learned + " ELSE LEAST(" + delayedEventTime(a, viewDelays(view)) + ", " + learned + ") END"
	}
	return "COALESCE(" + a + ".source_recorded_at, " + fallback + ")"
}

// knownOf is the known-view report of a counted candidate at T: its known_at
// and basis (domain.KnownBasis*), the same rule as knownAtExpr.
func knownOf(c Candidate, at time.Time, view string) (*time.Time, string) {
	if c.SourceRecordedAt != nil {
		t := c.SourceRecordedAt.UTC()
		return &t, domain.KnownBasisRecorded
	}
	learned := c.AppliedAt
	if c.LearnedAt != nil {
		learned = *c.LearnedAt
	}
	learned = learned.UTC()
	if !learned.After(at) {
		return &learned, domain.KnownBasisLearned
	}
	if v := viewBase(view); v == viewKnownEstimate || v == viewKnownHistory {
		t := c.At.UTC().Add(delayOf(viewDelays(view), c.Source, c.Predicate))
		if learned.Before(t) {
			t = learned
		}
		if v == viewKnownHistory {
			// Counted while learned after T: only a declared history load's
			// row is (knownCountsFrom), so its basis says so.
			return &t, domain.KnownBasisHistoryLoad
		}
		return &t, domain.KnownBasisEstimated
	}
	return &learned, domain.KnownBasisUnrecorded
}

// neverRetired renders "the row's identity was never retired": no
// typed_row_retirements row, the current state every retirement-log entry's
// ref has (RetireRows writes both in one statement; migration 0070 copied the
// log from it). A cheap primary-key probe in front of the per-row interval
// check (NotRetiredAt's ORDER BY … LIMIT 1, which no planner decorrelates), so
// the interval is evaluated only for the few rows that were ever retired.
func neverRetired(a string) string {
	return `NOT EXISTS (SELECT 1 FROM typed_row_retirements rt0
		WHERE ` + RetirementMatches("rt0", a) + `)`
}

// ResolutionAsOf renders "the resolution row aliased a was the standing one at
// the T expression t" — the knowledge plane's as-of rule (the query plane's
// QueryAsOf renders the same predicate), reused for the knowledge-item
// candidates of an as-of object read (ADR-0161 D6).
func ResolutionAsOf(a, t string) string {
	return a + ".system_from <= " + t + " AND (" + a + ".system_to IS NULL OR " + a + ".system_to > " + t + ")"
}

// LinkConfirmedAsOf renders "the link aliased a was a confirmed, unretracted
// link at the T expression t, valid at t": recorded by t, not retracted by t,
// and confirmed then — its state, or for a link retracted since, the state it
// had before (links.prior_state, migration 0073; a row retracted before that
// column existed has none and is not counted: fail-closed).
func LinkConfirmedAsOf(a, t string) string {
	return linkConfirmedAt(a, t, a+".recorded_at <= "+t)
}

// linkConfirmedAsOfIn is LinkConfirmedAsOf in a history view. In a known
// view (ADR-0161 D6 revision 7) a confirmed link also counts when the
// observation rows of its evidence count at t: a history fill records the
// link long after the source knew it.
func linkConfirmedAsOfIn(a, t, view string) string {
	if !isKnownView(view) {
		return LinkConfirmedAsOf(a, t)
	}
	return linkConfirmedAt(a, t, "("+a+".recorded_at <= "+t+" OR EXISTS (SELECT 1 FROM observations lo WHERE lo.evidence_id = "+
		a+".evidence_id AND lo.namespace_id = "+a+".namespace_id AND "+knownCountsFrom("lo", view)+" <= "+t+"))")
}

func linkConfirmedAt(a, t, recorded string) string {
	return recorded +
		" AND (" + a + ".retracted_at IS NULL OR " + a + ".retracted_at > " + t + ")" +
		" AND (" + a + ".state = '" + domain.LinkStateConfirmed + "' OR (" + a + ".state = '" + domain.LinkStateRetracted +
		"' AND " + a + ".prior_state = '" + domain.LinkStateConfirmed + "'))" +
		" AND (" + a + ".valid_from IS NULL OR " + a + ".valid_from <= " + t + ")" +
		" AND (" + a + ".valid_to IS NULL OR " + a + ".valid_to > " + t + ")"
}

// linkAdmittedAsOfIn is the link rule of a point-in-time read in the
// reader's link mode (ADR-0185 D2). Confirmed mode is linkConfirmedAsOfIn.
// confirmed_and_candidate also admits a candidate link recorded (or known)
// by t and valid at t that has NEVER been retracted: a candidate a person
// rejected later is not used for any t (ADR-0128 D4), unlike a confirmed
// link, which counts for the times before its retraction. The caller's
// link fence (sqlb.linkVisible) applies to both.
func linkAdmittedAsOfIn(a, t, view, mode string) string {
	confirmed := linkConfirmedAsOfIn(a, t, view)
	if mode != domain.ObjectLinksConfirmedAndCandidate {
		return confirmed
	}
	recorded := a + ".recorded_at <= " + t
	if isKnownView(view) {
		recorded = "(" + recorded + " OR EXISTS (SELECT 1 FROM observations lo WHERE lo.evidence_id = " +
			a + ".evidence_id AND lo.namespace_id = " + a + ".namespace_id AND " + knownCountsFrom("lo", view) + " <= " + t + "))"
	}
	candidate := recorded + " AND " + a + ".state = '" + domain.LinkStateCandidate + "' AND " + a + ".retracted_at IS NULL" +
		" AND (" + a + ".valid_from IS NULL OR " + a + ".valid_from <= " + t + ")" +
		" AND (" + a + ".valid_to IS NULL OR " + a + ".valid_to > " + t + ")"
	return "((" + confirmed + ") OR (" + candidate + "))"
}

// linkStateExpr is the state a link admitted by linkAdmittedAsOfIn had: a
// candidate, or confirmed (a link retracted since counts by its prior state,
// which the rule requires to be confirmed).
func linkStateExpr(a string) string {
	return "CASE WHEN " + a + ".state = '" + domain.LinkStateCandidate + "' THEN '" + domain.LinkStateCandidate + "' ELSE '" +
		domain.LinkStateConfirmed + "' END"
}

// histPair is one (entity, T) of a history read; Ord is its 1-based position.
type histPair struct {
	Entity string
	At     time.Time
}

// pairsCTE binds pairs and renders the CTE p(entity, t, ord).
func (b *sqlb) pairsCTE(pairs []histPair) string {
	ents := make([]string, len(pairs))
	ts := make([]time.Time, len(pairs))
	for i, p := range pairs {
		ents[i], ts[i] = p.Entity, p.At.UTC()
	}
	return "WITH p AS (SELECT x.entity, x.t, x.ord FROM unnest(" + b.arg(ents) + "::text[], " + b.arg(ts) +
		"::timestamptz[]) WITH ORDINALITY AS x(entity, t, ord))"
}

// histRaw is what history offers one pair: its fenced candidates, links and
// mint.
type histRaw struct {
	Cands []Candidate
	Links []rawLink
	// HasHandle: the entity has an entities row; Minted: created by T;
	// MintVisible: the reader may read the mint (evidence narrowed by the
	// minting row's classification, ADR-0158 D4).
	HasHandle   bool
	Minted      bool
	MintVisible bool
	CreatedAt   time.Time
	FirstSeen   string
	// Conf is each source's latest confirmation of the entity by T (its
	// admitted, readable deliveries' learned time), read when histOpts.Conf.
	Conf map[string]time.Time
}

type rawLink struct {
	domain.ObjectLink
	From, To string
}

// histOpts selects what a history read fetches.
type histOpts struct {
	View   string
	Window *domain.ObjectTimeWindow
	Links  bool
	// LinkMode is the reader's link mode (ADR-0185 D2); "" is confirmed.
	LinkMode string
	// Conf reads the sources' confirmations (freshness, ADR-0161 D9).
	Conf bool
	// Props, when not nil, reads only the candidates of these predicates
	// (observations and item values): a reader that uses a few properties
	// (an as-of list's fields, conditions, sort, groups and metrics) ranks
	// only their candidates (ENG-2703). Current is per property, so each
	// read property's winner is the one a full read picks; existence is not
	// (it counts every declared value), so a caller that narrows re-reads in
	// full the pairs the narrowed read finds absent (statesAt).
	// Confirmations (Conf) are per source over every delivery: never narrowed.
	Props []string
}

// readHistory reads every pair's candidates (and links and mint) in view, in
// chunks; the result is indexed like pairs.
func readHistory(ctx context.Context, tx pgx.Tx, scope *domain.TagPredicate, reg *domain.KindRegistry,
	ns string, pairs []histPair, o histOpts) ([]histRaw, error) {
	out := make([]histRaw, len(pairs))
	for start := 0; start < len(pairs); start += historyChunk {
		end := min(start+historyChunk, len(pairs))
		chunk, part := pairs[start:end], out[start:end]
		// Each family's statement is timed for the read metrics (stmtStart is
		// a no-op without an observed read); rows counted from what it added.
		obs, t0 := stmtStart(ctx)
		n0 := countCands(part)
		if err := readObservationCands(ctx, tx, scope, ns, chunk, o, part); err != nil {
			return nil, fmt.Errorf("objects: as-of observations: %w", err)
		}
		n1 := countCands(part)
		obs.stmtDone(ctx, familyObservations, t0, n1-n0)
		obs, t0 = stmtStart(ctx)
		if err := readItemCands(ctx, tx, scope, reg, ns, chunk, o, part); err != nil {
			return nil, fmt.Errorf("objects: as-of items: %w", err)
		}
		obs.stmtDone(ctx, familyItems, t0, countCands(part)-n1)
		obs, t0 = stmtStart(ctx)
		if err := readMints(ctx, tx, scope, ns, chunk, part); err != nil {
			return nil, fmt.Errorf("objects: as-of mints: %w", err)
		}
		if obs != nil {
			obs.stmtDone(ctx, familyMints, t0, countWhere(part, func(h histRaw) int { return b2i(h.HasHandle) }))
		}
		if o.Links {
			obs, t0 = stmtStart(ctx)
			l0 := countWhere(part, func(h histRaw) int { return len(h.Links) })
			if err := readLinksAsOf(ctx, tx, scope, ns, chunk, o.View, o.LinkMode, part); err != nil {
				return nil, fmt.Errorf("objects: as-of links: %w", err)
			}
			if obs != nil {
				obs.stmtDone(ctx, familyLinks, t0, countWhere(part, func(h histRaw) int { return len(h.Links) })-l0)
			}
		}
		if o.Conf {
			obs, t0 = stmtStart(ctx)
			if err := readConfirmationsAsOf(ctx, tx, scope, ns, chunk, o.View, part); err != nil {
				return nil, fmt.Errorf("objects: as-of confirmations: %w", err)
			}
			if obs != nil {
				obs.stmtDone(ctx, familyConfirmations, t0, countWhere(part, func(h histRaw) int { return len(h.Conf) }))
			}
		}
	}
	n := 0
	for _, h := range out {
		n += len(h.Cands)
	}
	addCandidates(ctx, n) // read metrics (metrics.go, ENG-2693)
	return out, nil
}

func countCands(part []histRaw) int {
	return countWhere(part, func(h histRaw) int { return len(h.Cands) })
}

func countWhere(part []histRaw, f func(histRaw) int) int {
	n := 0
	for _, h := range part {
		n += f(h)
	}
	return n
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// rowSource renders the source of the observation aliased a as the as-of
// candidate reads group and rank it: the row's logical_source, "" when it
// has none. Every typed-row writer copies it from the evidence's source_id
// inside the insert (migration 0092, postgres.logicalSourceExpr) and 0092
// filled it for older rows, so it equals the evidence's source_id (empty
// without evidence) with no per-row join with evidence (ENG-2723).
func rowSource(a string) string { return "COALESCE(" + a + ".logical_source, '')" }

// historyChunk is how many pairs one history statement binds.
const historyChunk = 100

// readObservationCands: per pair, per (predicate, source, value type) the latest
// observation by event time among the rows the view admits at the pair's T and
// the reader may read — all Current needs (it ranks by source and keeps only
// declared types), as readCandidates does for "now".
//
// Each pair is read by its own LATERAL subquery, the DISTINCT ON inside it
// (ENG-2703). The view and the fence are in the subquery's WHERE, so every
// candidate is checked before the winner is chosen (A1), exactly as in the
// flat join this replaces. The flat join let the planner decorrelate the
// fence's EXISTS into a join with evidence: for a restricted reader it then
// joined the few readable evidence rows with a sequential scan of every
// observation (2.3 s per chunk of 100 pairs at 1.5M rows) instead of the
// per-entity index scan the unrestricted reader got. A subquery with
// DISTINCT ON is never pulled up, so each pair is an index scan on its
// entity whatever the fence, and each sort is one entity's rows.
//
// The view's retirement part is checked on the winners, not on every row
// (ENG-2715). Ranking a group's rows by every other condition, then probing
// typed_row_retirements and its log for the first row only, picks the same
// row as probing every row first: the winner is the first row in rank order
// that passes all conditions, so when that first row is not retired it is
// the winner. When it is retired, the group is read again with the whole
// view, ordered and stopped at its first row (the fallback; about one group
// in twenty in the read benchmark). The fence stays on every row of both
// reads, so access is still checked on every candidate before the winner
// (A1). Probing every row cost two index probes per row, about 65% of the
// statement at 260 rows per entity.
func readObservationCands(ctx context.Context, tx pgx.Tx, scope *domain.TagPredicate, ns string,
	pairs []histPair, o histOpts, out []histRaw) error {
	sql, args := observationCandsSQL(scope, ns, pairs, o)
	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return err
	}
	return scanObservationCands(rows, out)
}

// observationCandsSQL is readObservationCands's statement and its arguments.
func observationCandsSQL(scope *domain.TagPredicate, ns string, pairs []histPair, o histOpts) (string, []any) {
	b := &sqlb{scope: scope}
	nsArg := b.arg(ns)
	// filters renders the conditions both reads share on alias a: entity,
	// window, properties and the fence (args bound per use).
	filters := func(a string) string {
		f := a + ".namespace_id = " + nsArg + " AND " + a + ".entity_id = p.entity"
		if o.Window != nil {
			f += " AND " + a + ".occurred_at >= " + b.arg(o.Window.From.UTC()) + " AND " + a + ".occurred_at < " + b.arg(o.Window.To.UTC())
		}
		if o.Props != nil {
			f += " AND " + a + ".predicate = ANY(" + b.arg(o.Props) + "::text[])"
		}
		return f + b.typedRowVisible(a+".evidence_id", a+".classification")
	}
	// cols is the candidate as the scans below read it from observation a
	// alone; identity adds the parts viewRetirement probes. The source is the
	// row's own logical_source (ENG-2723), not its evidence's source_id.
	cols := func(a string) string {
		return `p.ord, ` + a + `.id, ` + a + `.predicate, ` + a + `.value_type, ` + a + `.value_date, ` + a + `.value_number, ` +
			a + `.value_text, ` + a + `.value_entity_id, ` + a + `.value_decimal::text AS value_decimal, ` + a + `.occurred_at, ` +
			rowSource(a) + ` AS src, ` + a + `.evidence_id, ` + a + `.classification, ` + a + `.learned_at, ` + a + `.created_at, ` +
			`COALESCE(` + a + `.mapping_revision, 0) AS mrev, ` + a + `.measurement, COALESCE(` + a + `.unit, '') AS unit, ` +
			a + `.source_recorded_at, COALESCE(` + a + `.source_revision, '') AS srev`
	}
	const out1 = `w.ord, w.id, w.predicate, w.value_type, w.value_date, w.value_number, w.value_text, w.value_entity_id, w.value_decimal,
			w.occurred_at, w.src, w.evidence_id, w.classification, w.learned_at, w.created_at, w.mrev,
			w.measurement, w.unit, w.source_recorded_at, w.srev`
	// The evidence row is joined once per chosen candidate, after the
	// winner (or the fallback's row) is picked, for the tags and parties the
	// candidate carries — never once per observation row ranked.
	sql := b.pairsCTE(pairs) + `
		SELECT c.ord, c.id, c.predicate, c.value_type, c.value_date, c.value_number, c.value_text, c.value_entity_id, c.value_decimal,
			c.occurred_at, c.src, e.classification AS ev_classification, e.parties AS ev_parties,
			COALESCE('ev_' || c.evidence_id::text, '') AS ev_ref, c.classification, c.learned_at, c.created_at, c.mrev,
			c.measurement, c.unit, c.source_recorded_at, c.srev, COALESCE(e.history_load, FALSE) AS ev_history_load
		FROM p CROSS JOIN LATERAL (
		SELECT DISTINCT ON (o.predicate, ` + rowSource("o") + `, o.value_type) ` + cols("o") + `,
			o.namespace_id, o.base_ref, o.mapping_revision, o.source_revision_key, o.source_revision
		FROM observations o
		WHERE ` + filters("o") + viewAdmission("o", "p.t", o.View) + `
		ORDER BY o.predicate, ` + rowSource("o") + `, o.value_type, ` + LatestRowOrder("o") + `) w
		CROSS JOIN LATERAL (SELECT TRUE` + viewRetirement("w", "p.t", o.View) + ` AS kept OFFSET 0) r
		CROSS JOIN LATERAL (
		SELECT ` + out1 + ` WHERE r.kept
		UNION ALL
		SELECT f.* FROM (SELECT ` + cols("o2") + `
			FROM observations o2
			WHERE ` + filters("o2") + ` AND o2.predicate = w.predicate AND o2.value_type = w.value_type
			  AND ` + rowSource("o2") + ` = w.src` + viewPredicate("o2", "p.t", o.View) + `
			ORDER BY ` + LatestRowOrder("o2") + ` LIMIT 1) f WHERE NOT r.kept) c
		LEFT JOIN evidence e ON e.id = c.evidence_id`
	return sql, b.args
}

// scanObservationCands reads observationCandsSQL's rows into out, by pair.
func scanObservationCands(rows pgx.Rows, out []histRaw) error {
	defer rows.Close()
	for rows.Next() {
		var c Candidate
		var ord, id int64
		var tags, parties, rowTags []string
		var learned *time.Time
		var mrev int32
		var measurement []byte
		var recorded *time.Time
		var rev string
		if err := scanValue(rows, &c, func(v ...any) []any {
			return append([]any{&ord, &id}, append(v, &c.At, &c.Source, &tags, &parties, &c.EvidenceID, &rowTags,
				&learned, &c.AppliedAt, &mrev, &measurement, &c.Unit, &recorded, &rev, &c.HistoryLoad)...)
		}); err != nil {
			return err
		}
		c.SourceOrder = SourceOrderOf(rev)
		if len(measurement) > 0 { // ADR-0161 D4, as readCandidates reads it
			var m domain.MeasurementContext
			if err := json.Unmarshal(measurement, &m); err != nil {
				return fmt.Errorf("objects: measurement of observation %d: %w", id, err)
			}
			c.Measurement = &m
		}
		c.ID = fmt.Sprintf("o%020d", id)
		c.Tags, c.Parties = tags, parties
		if c.Tags != nil && c.Parties == nil {
			c.Parties = []string{}
		}
		if len(rowTags) > 0 {
			c.RowTags = rowTags
		}
		c.AppliedAt = c.AppliedAt.UTC()
		if learned != nil {
			l := learned.UTC()
			c.LearnedAt = &l
		}
		if recorded != nil {
			r := recorded.UTC()
			c.SourceRecordedAt = &r
		}
		c.MappingRevision = int(mrev)
		out[ord-1].Cands = append(out[ord-1].Cands, c)
	}
	return rows.Err()
}

// readItemCands: per pair, every value of every knowledge item that was a
// resolution winner about the entity at the pair's T (ResolutionAsOf) and that
// the reader may read (its classification). Items are a person's or a
// producer's word, not mapping output: both views read them by system time.
func readItemCands(ctx context.Context, tx pgx.Tx, scope *domain.TagPredicate, reg *domain.KindRegistry, ns string,
	pairs []histPair, o histOpts, out []histRaw) error {
	b := &sqlb{scope: scope}
	sql := b.pairsCTE(pairs) + `
		SELECT p.ord, r.kind, r.actor, ki.id, ki.asserted_by, ki.asserted_at, ki.classification, COALESCE('ev_' || ki.evidence_id::text, ''),
			sv.predicate, sv.value_type, sv.value_date, sv.value_number, sv.value_text, sv.value_entity_id, sv.value_decimal::text, r.system_from
		FROM p JOIN resolutions r ON r.namespace_id = ` + b.arg(ns) + ` AND r.entity_id = p.entity AND ` + ResolutionAsOf("r", "p.t") + `
		JOIN knowledge_items ki ON ki.id = r.item_id AND NOT ki.negation
		JOIN statement_values sv ON sv.item_id = ki.id
		WHERE TRUE`
	if o.View != viewCurrent && o.View != viewKnownAdmit { // the event-time bound of the history views (eventBound)
		sql += " AND ki.asserted_at <= p.t"
	}
	if o.Window != nil {
		sql += " AND ki.asserted_at >= " + b.arg(o.Window.From.UTC()) + " AND ki.asserted_at < " + b.arg(o.Window.To.UTC())
	}
	if o.Props != nil {
		sql += " AND sv.predicate = ANY(" + b.arg(o.Props) + "::text[])"
	}
	fence, fargs := sqlfence.TextArray("ki.classification").Where(scope, len(b.args))
	b.args = append(b.args, fargs...)
	sql += fence + " ORDER BY p.ord, ki.id, sv.predicate"
	rows, err := tx.Query(ctx, sql, b.args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	seen := map[string]bool{}
	for rows.Next() {
		var c Candidate
		var ord int64
		var kind, actor, itemID string
		var tags []string
		var from time.Time
		if err := scanValue(rows, &c, func(v ...any) []any {
			return append(append([]any{&ord, &kind, &actor, &itemID, &c.Source, &c.At, &tags, &c.EvidenceID}, v...), &from)
		}); err != nil {
			return err
		}
		if reg.EntityScoped(kind) && actor != domain.ResolutionActorAll {
			continue
		}
		key := strconv.FormatInt(ord, 10) + "\x00" + itemID + "\x00" + c.Predicate
		if seen[key] {
			continue // one item can win two resolution rows
		}
		seen[key] = true
		c.ID = "i" + itemID
		c.Tags, c.Parties = tags, []string{}
		if c.Tags == nil {
			c.Tags = []string{}
		}
		from = from.UTC()
		c.AppliedAt, c.LearnedAt = from, &from
		out[ord-1].Cands = append(out[ord-1].Cands, c)
	}
	return rows.Err()
}

// readMints reads each pair's entity handle: whether it was minted by T and
// whether the reader may read the mint.
func readMints(ctx context.Context, tx pgx.Tx, scope *domain.TagPredicate, ns string, pairs []histPair, out []histRaw) error {
	b := &sqlb{scope: scope}
	sql := b.pairsCTE(pairs) + `
		SELECT p.ord, en.created_at, en.created_at <= p.t, (TRUE` + b.typedRowVisible("en.first_seen_evidence", "en.first_seen_classification") + `),
			COALESCE('ev_' || en.first_seen_evidence::text, '')
		FROM p JOIN entities en ON en.id = p.entity AND en.namespace_id = ` + b.arg(ns)
	rows, err := tx.Query(ctx, sql, b.args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var ord int64
		var h histRaw
		if err := rows.Scan(&ord, &h.CreatedAt, &h.Minted, &h.MintVisible, &h.FirstSeen); err != nil {
			return err
		}
		h.HasHandle, h.CreatedAt = true, h.CreatedAt.UTC()
		r := &out[ord-1]
		r.HasHandle, r.Minted, r.MintVisible, r.CreatedAt, r.FirstSeen = h.HasHandle, h.Minted, h.MintVisible, h.CreatedAt, h.FirstSeen
	}
	return rows.Err()
}

// readLinksAsOf reads each pair's links that were confirmed at T
// (LinkConfirmedAsOf), or in confirmed_and_candidate mode also never-retracted
// candidates (linkAdmittedAsOfIn), and that the reader may read
// (sqlfence.LinkExists), newest first, at most getMaxLinks per pair
// (GetObject's bound), each with its state, confidence and producer.
func readLinksAsOf(ctx context.Context, tx pgx.Tx, scope *domain.TagPredicate, ns string, pairs []histPair, view, mode string, out []histRaw) error {
	b := &sqlb{scope: scope}
	nsArg := b.arg(ns)
	sel := `SELECT p.ord, l.id, l.relation, l.family, l.from_ref, l.to_ref, COALESCE('ev_' || l.evidence_id::text, ''), l.asserted_at, l.valid_from, l.valid_to,
		` + linkStateExpr("l") + `, l.confidence::float8, COALESCE(l.producer, ''),
		ARRAY(SELECT 'ev_' || se::text FROM unnest(l.supporting_evidence) se ORDER BY 1)
		FROM p JOIN links l ON l.namespace_id = ` + nsArg + ` AND `
	cond := ` WHERE ` + linkAdmittedAsOfIn("l", "p.t", view, mode) + b.linkVisible("l")
	sql := b.pairsCTE(pairs) + `
		SELECT * FROM (` + sel + `l.from_ref = '` + domain.RefPrefixEntity + `' || p.entity` + cond + `
		UNION ` + sel + `l.to_ref = '` + domain.RefPrefixEntity + `' || p.entity` + cond + `) x
		ORDER BY 1, 8 DESC, 2`
	rows, err := tx.Query(ctx, sql, b.args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var ord int64
		var l rawLink
		if err := rows.Scan(&ord, &l.LinkID, &l.Relation, &l.Family, &l.From, &l.To, &l.EvidenceID, &l.AssertedAt, &l.ValidFrom, &l.ValidTo,
			&l.State, &l.Confidence, &l.Producer, &l.SupportingEvidence); err != nil {
			return err
		}
		if len(out[ord-1].Links) >= getMaxLinks {
			continue
		}
		l.AssertedAt = l.AssertedAt.UTC()
		out[ord-1].Links = append(out[ord-1].Links, l)
	}
	return rows.Err()
}

// typedLink renders a raw link as seen from entityID (GetObject's shape).
func typedLink(kinds *domain.KindRegistry, rels *domain.RelationRegistry, entityID string, raw rawLink) domain.ObjectLink {
	l := raw.ObjectLink
	ref := domain.EntityRef(entityID)
	l.Direction, l.OtherRef, l.Label = domain.ObjectLinkOut, raw.To, l.Relation
	if raw.From != ref {
		l.Direction, l.OtherRef = domain.ObjectLinkIn, raw.From
		if rs, ok := rels.Spec(l.Relation); ok && rs.Inverse != "" {
			l.Label = rs.Inverse
		}
	}
	if id, ok := strings.CutPrefix(l.OtherRef, domain.RefPrefixEntity); ok {
		if k, ok := kinds.ObjectKind(id); ok {
			l.OtherKind = k.Kind
		} else if stem, ok := domain.EntityKindFromID(id); ok {
			l.OtherKind = stem
		}
	}
	return l
}

// overwrittenSince reads the connection dates of the (source, property) pairs
// of kind whose history coverage is `overwritten` (ADR-0161 D7): keyed
// source + "\x00" + property. Coverage is the source's own statement about
// its history, not a row of anyone's data: it carries no fence.
func overwrittenSince(ctx context.Context, tx pgx.Tx, kind string) (map[string]time.Time, error) {
	rows, err := tx.Query(ctx, `SELECT source_id, property, connected_at FROM source_history_coverage
		WHERE kind IN ($1, '') AND coverage = $2 ORDER BY kind`, kind, string(domain.CoverageOverwritten))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]time.Time{}
	for rows.Next() {
		var src, prop string
		var at time.Time
		if err := rows.Scan(&src, &prop, &at); err != nil {
			return nil, err
		}
		out[src+"\x00"+prop] = at.UTC() // ordered by kind: the kind's own row ('' sorts first) wins
	}
	return out, rows.Err()
}

// readConfirmationsAsOf reads, per pair, each source's latest confirmation of
// the entity by the pair's T: the learned time of its deliveries the view
// admits at T and the reader may read, and its standing items' resolution
// times — the freshness clock of an as-of answer (ADR-0161 D9), fenced like
// every candidate so a hidden delivery never makes a value look fresh.
func readConfirmationsAsOf(ctx context.Context, tx pgx.Tx, scope *domain.TagPredicate, ns string, pairs []histPair, view string, out []histRaw) error {
	b := &sqlb{scope: scope}
	nsArg := b.arg(ns)
	// The freshness clock: learned times, or in a known view the known_at the
	// counted rows report (D9 "measures from known_at", D6 revision 7).
	clock := learnedExpr("o")
	if isKnownView(view) {
		clock = knownAtExpr("o", "p.t", view)
	}
	// One LATERAL aggregate per pair, as readObservationCands reads its
	// candidates (ENG-2703): the fence stays per row, inside the subquery, and
	// cannot turn into a scan of every observation.
	sql := b.pairsCTE(pairs) + `
		SELECT p.ord, c.src, c.at FROM p CROSS JOIN LATERAL (
		SELECT COALESCE(e.source_id, '') AS src, max(` + clock + `) AS at
		FROM observations o
		LEFT JOIN evidence e ON e.id = o.evidence_id
		WHERE o.namespace_id = ` + nsArg + ` AND o.entity_id = p.entity` + viewPredicate("o", "p.t", view) + b.typedRowVisible("o.evidence_id", "o.classification") + `
		GROUP BY 1) c
		UNION ALL
		SELECT p.ord, ki.asserted_by, max(r.system_from)
		FROM p JOIN resolutions r ON r.namespace_id = ` + nsArg + ` AND r.entity_id = p.entity AND ` + ResolutionAsOf("r", "p.t") + `
		JOIN knowledge_items ki ON ki.id = r.item_id`
	fence, fargs := sqlfence.TextArray("ki.classification").Where(scope, len(b.args))
	b.args = append(b.args, fargs...)
	sql += " WHERE TRUE" + fence + " GROUP BY 1, 2"
	rows, err := tx.Query(ctx, sql, b.args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var ord int64
		var src string
		var at time.Time
		if err := rows.Scan(&ord, &src, &at); err != nil {
			return err
		}
		r := &out[ord-1]
		if r.Conf == nil {
			r.Conf = map[string]time.Time{}
		}
		if cur, ok := r.Conf[src]; !ok || at.After(cur) {
			r.Conf[src] = at.UTC()
		}
	}
	return rows.Err()
}
