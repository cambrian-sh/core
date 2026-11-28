package objects

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/cambrian-sh/core/domain"
)

// The read side's only I/O (ADR-0149 D8: validate → plan → encode are pure;
// exec runs the one statement). List and Get take the caller's predicate as a
// required parameter; the principal → predicate step is the kernel's
// (authz.ScopedObjects), never a plugin's.

// StatementTimeout bounds every statement the reader runs (ADR-0149 D6
// principle 6: SET LOCAL statement_timeout per query). A fixed bound beside
// the request bounds (page size, hops, buckets), not a tunable.
const StatementTimeout = 5 * time.Second

// Reader answers objects requests over the object tables.
type Reader struct {
	pool      *pgxpool.Pool
	kinds     domain.KindSource
	relations domain.RelationSource
	// history answers the declarations in force at an as-of time (ADR-0161
	// D6); nil when the kind source is a fixed registry, which never changed.
	history domain.DeclarationHistory
	clock   func() time.Time
	// metrics receives every read's sample (metrics.go, ENG-2693); never nil.
	metrics domain.ObjectReadRecorder
	// linkMode is the point-in-time reads' link mode (ADR-0185 D2):
	// domain.ObjectLinksConfirmed unless built WithCandidateLinks. Fixed at
	// construction; there is no setter.
	linkMode string
}

// WithCandidateLinks builds a reader whose point-in-time reads (the batched
// read, as-of reads, as-of lists' link filters) also admit candidate links
// that were never retracted, each returned with its state and confidence
// (ADR-0185 D2, owner decision W2). The scope fences apply to them exactly as
// to confirmed links. Only the kernel's study-layer reader is built with it
// (app/substrate.go; TestCandidateLinkReaderCallSites lists every caller):
// chat answers, list_objects, monitors, rules and actions keep confirmed
// links only, and alias closure (ADR-0128 D10) never reads this reader.
func WithCandidateLinks() ReaderOption {
	return func(r *Reader) { r.linkMode = domain.ObjectLinksConfirmedAndCandidate }
}

// LinkMode is the reader's link mode.
func (r *Reader) LinkMode() string { return r.linkMode }

// ReaderOption configures a Reader.
type ReaderOption func(*Reader)

// WithClock sets the reader's clock: "now", the evaluation time of a current
// read (a series window ending now; ADR-0161 D9 freshness). Production uses
// time.Now (the default); the owner's resolution of 2026-11-20 makes it a
// reader option rather than a test hook, since current reads need "now" as
// their evaluation time T.
func WithClock(now func() time.Time) ReaderOption {
	return func(r *Reader) {
		if now != nil {
			r.clock = now
		}
	}
}

// NewReader builds the reader over the live declarations (the same sources the
// maintainer and the generator read). When kinds also keeps its history (the
// live ontology does: domain.DeclarationHistory), observed as-of reads are
// computed under the declarations in force at T (declarationsAt); a fixed
// registry never changes, so it is its own history.
func NewReader(pool *pgxpool.Pool, kinds domain.KindSource, relations domain.RelationSource, opts ...ReaderOption) *Reader {
	r := &Reader{pool: pool, kinds: kinds, relations: relations, clock: time.Now, metrics: domain.NoopObjectReadRecorder{},
		linkMode: domain.ObjectLinksConfirmed}
	if h, ok := kinds.(domain.DeclarationHistory); ok {
		r.history = h
	}
	for _, o := range opts {
		o(r)
	}
	return r
}

// declarationsAt returns the kind and relation registries an as-of read in
// view answers under for ns at t, and states (ADR-0161 D6 revision 8, owner
// decision 2026-11-22 on ENG-2618): the observed view — what Cambrian held at
// T — uses the declarations in force at T; the reconstructed and known views —
// what Cambrian would hold at T under today's mappings — use today's, so a
// history fill older than the kind it fills can be read. Rejected: the
// earliest declaration for any T before it, which still applies an old
// version to a view that means "today's mappings". Without a history the
// current ones — a fixed registry is the same at every time. view is the
// public or the internal view name; an unknown one is refused by checkAsOf
// before any row is read, so it falls to today's declarations here.
func (r *Reader) declarationsAt(ns string, t time.Time, view string) (*domain.KindRegistry, *domain.RelationRegistry) {
	if r.history != nil && view == domain.ObjectViewObserved {
		s := r.history.DeclarationsAt(ns, t)
		return s.Kinds, s.Relations
	}
	return r.kinds.KindsFor(ns), r.relations.RelationsFor(ns)
}

// sourcesAt is declarationsAt as the fixed sources validate takes.
func (r *Reader) sourcesAt(ns string, t time.Time, view string) (domain.KindSource, domain.RelationSource) {
	k, rel := r.declarationsAt(ns, t, view)
	return k, rel
}

// now is the reader's evaluation time of a current read.
func (r *Reader) now() time.Time { return r.clock().UTC() }

func errorsIsNotFound(err error) bool { return errors.Is(err, domain.ErrObjectNotFound) }

// List answers one objects request (ADR-0149 D6) as the holder of scope.
func (r *Reader) List(ctx context.Context, scope *domain.TagPredicate, q domain.ObjectsQuery) (_ domain.ObjectsResult, err error) {
	ctx, obs := r.startRead(ctx, shapeList, listView(q))
	defer func() { obs.done(ctx, err) }()
	if scope == nil {
		return domain.ObjectsResult{}, domain.ErrQueryScopeMissing
	}
	kinds, relations := r.kinds, r.relations
	if q.AsOf != nil && !q.AsOf.At.IsZero() {
		// An as-of list is validated and answered under the declarations of
		// its view (ADR-0161 D6 revision 8): in the observed view a property
		// declared after T is not a property of the kind as of T; the other
		// views read under today's declarations.
		kinds, relations = r.sourcesAt(orDefault(q.Namespace), q.AsOf.At.UTC(), q.AsOf.View)
	}
	c, err := validate(q, kinds, relations)
	if err != nil {
		return domain.ObjectsResult{}, err
	}
	obs.resolved(c.Namespace, c.Spec.Kind)
	c.At = r.now() // the evaluation time of freshness (ADR-0161 D9)
	if c.AsOf != nil {
		return r.listAsOf(ctx, scope, q, c, kinds.KindsFor(c.Namespace), relations.RelationsFor(c.Namespace))
	}
	out := domain.ObjectsResult{Kind: c.Spec.Kind, DeclVersion: c.DeclVersion}
	if c.Group {
		err = r.read(ctx, func(tx pgx.Tx) error {
			if err := listRebuildCheck(ctx, tx, c); err != nil {
				return err
			}
			vis, rt, err := visibleClasses(ctx, tx, c, scope)
			if err != nil {
				return err
			}
			if c.Totals { // GroupTotals: the groups added up, one bucket
				c.GroupBy = nil
			}
			sql, args := planGroup(c, scope, vis, rt)
			out.Groups, out.Truncated, err = scanGroups(ctx, tx, c, sql, args)
			if err != nil || !c.Classes {
				return err
			}
			// ENG-2892: the labels of what the request counted, read in the
			// same snapshot under the same fence.
			csql, cargs := planClasses(c, scope, vis, rt)
			return tx.QueryRow(ctx, csql, cargs...).Scan(&out.Classes)
		})
		return out, err
	}
	cur, err := decodeToken(q, c)
	if err != nil {
		return domain.ObjectsResult{}, err
	}
	err = r.read(ctx, func(tx pgx.Tx) error {
		if err := listRebuildCheck(ctx, tx, c); err != nil {
			return err
		}
		vis, rt, err := visibleClasses(ctx, tx, c, scope)
		if err != nil {
			return err
		}
		sql, args := planList(c, scope, cur, vis, rt)
		rows, err := tx.Query(ctx, sql, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		var lastKeys []any
		for rows.Next() {
			vals, err := rows.Values()
			if err != nil {
				return err
			}
			if len(out.Rows) == c.PageSize {
				out.NextPageToken = encodeToken(q, c, lastKeys, out.Rows[len(out.Rows)-1].EntityID)
				break
			}
			id, _ := vals[0].(string)
			lastKeys = vals[1 : 1+len(c.OrderBy)]
			row := domain.ObjectRow{EntityID: id}
			for i, f := range c.Fields {
				if v, ok := typedValue(f, vals[1+len(c.OrderBy)+i]); ok {
					row.Values = append(row.Values, domain.ObjectValue{Property: f.Name, Value: v,
						Unit: unitOr("", c.Spec, f.Name)})
				}
			}
			out.Rows = append(out.Rows, row)
		}
		return rows.Err()
	})
	return out, err
}

// visibleClasses reads, in the request's snapshot, which row classifications
// it holds (planRowTagged; for a filtered caller only — ScopeMaintenance renders
// no fence) and the caller's visible fence classes V (planVisible) when the
// request needs the existence rule (nil otherwise).
func visibleClasses(ctx context.Context, tx pgx.Tx, c checked, scope *domain.TagPredicate) ([]int32, rowTagged, error) {
	var rt rowTagged
	if scope.Unfiltered() {
		return nil, rt, nil
	}
	if err := tx.QueryRow(ctx, planRowTagged(c)).Scan(&rt.Values, &rt.Links); err != nil {
		return nil, rt, err
	}
	if !needsExistence(c, scope) {
		return nil, rt, nil
	}
	sql, args := planVisible(scope, rt.Values)
	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return nil, rt, err
	}
	vis, err := pgx.CollectRows(rows, pgx.RowTo[int32])
	if err != nil {
		return nil, rt, err
	}
	if vis == nil {
		vis = []int32{} // binds '{}' (no class visible), never NULL
	}
	return vis, rt, nil
}

// read runs fn in a read-only transaction under the statement timeout.
//
// REPEATABLE READ: a request may run up to three statements (the row-tags
// probe, the visible classes, then the query), and all must see one snapshot,
// so a row rewritten between them is judged by the classes of the same moment,
// and a row-classified row the query sees is one the probe saw (ADR-0158; the
// plan renders the row-tags fence only when the probe found one). A read-only transaction never
// fails serialization.
//
// jit = off: the planner's cost estimate for a fenced statement is inflated by
// the fence's correlated SubPlans and crosses the JIT thresholds, and JIT
// compile time then dominated (3.3 s of 5.8 s for an unfiltered group at 10^5,
// investigations/2026-11-13-unfiltered-listobjects-existence-cost.md). The
// statements here are short, bounded and index-driven: compilation never pays
// back.
//
// plan_cache_mode = force_custom_plan: the existence rule binds the caller's
// visible classes as an array, and Postgres hashes `x = ANY(array)` only when
// the array is a constant at planning time — a custom plan. pgx prepares and
// caches statements, and after five executions Postgres may switch to a
// generic plan in which the array is a parameter and every row scans it
// linearly: at 10^5 orders an unfiltered group took 588 ms instead of 229 with
// 49 visible classes and 15.3 s instead of 264 ms with 20,049
// (T-20261113-unfiltered-listobjects-group-list-under-a).
func (r *Reader) read(ctx context.Context, fn func(pgx.Tx) error) error {
	opts := pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
	err := pgx.BeginTxFunc(ctx, r.pool, opts, func(tx pgx.Tx) error {
		// One round trip: Exec with no arguments uses the simple protocol.
		if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL statement_timeout = %d; SET LOCAL jit = off; "+
			"SET LOCAL plan_cache_mode = force_custom_plan", StatementTimeout.Milliseconds())); err != nil {
			return err
		}
		return fn(tx)
	})
	if err != nil {
		return fmt.Errorf("objects: read: %w", err)
	}
	return nil
}

func scanGroups(ctx context.Context, tx pgx.Tx, c checked, sql string, args []any) ([]domain.ObjectGroup, bool, error) {
	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	var out []domain.ObjectGroup
	truncated := false
	for rows.Next() {
		if len(out) == domain.ObjectsMaxGroups {
			truncated = true
			break
		}
		vals, err := rows.Values()
		if err != nil {
			return nil, false, err
		}
		var g domain.ObjectGroup
		for i, p := range c.GroupBy {
			v, _ := typedValue(p, vals[i])
			g.Key = append(g.Key, domain.ObjectValue{Property: p.Name, Value: v})
		}
		for i, m := range c.Metrics {
			raw := vals[len(c.GroupBy)+i]
			var v domain.StatementValue
			switch {
			case m.Prop == nil:
				n, _ := raw.(int64)
				v = domain.StatementValue{Type: "number", Number: float64(n)}
			case m.Fn == domain.ObjectMetricMin || m.Fn == domain.ObjectMetricMax:
				v, _ = typedValue(*m.Prop, raw)
			case m.Prop.Type == domain.ValueTypeDecimal:
				// sum/avg over NUMERIC stays NUMERIC: exact (ADR-0161 D2).
				v, _ = typedValue(*m.Prop, raw)
			default:
				v, _ = typedValue(prop{Name: m.Prop.Name, Type: "number"}, raw)
			}
			g.Metrics = append(g.Metrics, v)
		}
		k := len(c.GroupBy) + len(c.Metrics)
		for _, m := range c.Metrics {
			if !m.Currency {
				continue
			}
			if err := oneCurrency(m, vals[k]); err != nil {
				return nil, false, err
			}
			k++
		}
		out = append(out, g)
	}
	return out, truncated, rows.Err()
}

// typedValue converts a scanned column value of p to a typed value; false for
// NULL (absent or not visible).
func typedValue(p prop, raw any) (domain.StatementValue, bool) {
	v := domain.StatementValue{Predicate: p.Name, Type: p.Type}
	switch x := raw.(type) {
	case nil:
		return domain.StatementValue{}, false
	case float64:
		v.Number = x
	case time.Time:
		v.Date = x.UTC()
	case string:
		if p.Type == "entity" {
			v.EntityRef = x
		} else if p.Type == domain.ValueTypeGeometry {
			v.Geometry = x
		} else {
			v.Text = x
		}
	case pgtype.Numeric:
		d, ok := numericDecimal(x)
		if !ok {
			return domain.StatementValue{}, false
		}
		v.Decimal = d
	default:
		return domain.StatementValue{}, false
	}
	return v, true
}

// oneCurrency refuses a sum or avg over values in more than one currency
// (ADR-0161 D9: currencies are never converted, so such a figure means
// nothing); raw is the bucket's distinct currencies.
func oneCurrency(m metric, raw any) error {
	var units []string
	switch xs := raw.(type) {
	case []any:
		for _, x := range xs {
			if s, ok := x.(string); ok {
				units = append(units, s)
			}
		}
	case []string:
		units = xs
	}
	if len(units) <= 1 {
		return nil
	}
	sort.Strings(units)
	return fmt.Errorf("%w: %s of %q adds amounts in different currencies (%s); group by the currency or filter to one",
		domain.ErrCannotExpress, m.Fn, m.Prop.Name, strings.Join(units, ", "))
}
