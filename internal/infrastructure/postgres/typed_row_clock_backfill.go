package postgres

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PgTypedRowClockBackfill fills the typed-row clocks of rows written before
// migration 0068 (ADR-0161 D11): mapping_revision and source_revision parsed
// from the row's source_ref (the current `@r<n>#<rev>` form and the legacy
// `@r<n>`, whose source revision stays unknown), learned_at from the evidence
// row where one exists. applied_at needs nothing: it is created_at. What it
// cannot know stays NULL — the 0037 `time_basis ”` precedent — never a guess.
//
// It walks each table by primary key in batches (observations by id across its
// partitions, events by id), touches only the rows the migration marked
// clocks_backfill_pending, and records its cursor in typed_row_clock_backfill
// in the same transaction as the batch, so a restart resumes after the last
// committed batch and a batch is applied whole or not at all.
//
// It is an operator-free migration step of the kernel itself, serving no
// principal: it reads and writes typed-row columns only, never a value the
// fences decide on, and no read path waits for it (a NULL clock reads as
// unknown). Rows written by the current store are complete at insert.
//
// Migration 0079 (ADR-0147 D17, ENG-2475) finishes whatever it has not reached
// and marks both tables done before 0080 drops source_ref, so on a database at
// 0080 Step only reads its finished progress row. Should that row be missing,
// Step finds no pending row and finishes at once: the batch statement below,
// which parses source_ref, runs only while pending rows exist, which happens
// only on a schema older than 0080 (its tests' scratch schemas).
type PgTypedRowClockBackfill struct {
	pool *pgxpool.Pool
	// BatchSize is how many rows one transaction walks; <= 0 means
	// DefaultClockBackfillBatch.
	BatchSize int
	// RetryAfter is how long Run waits after a failed batch before trying
	// again; <= 0 means one minute.
	RetryAfter time.Duration
	log        *slog.Logger
}

// DefaultClockBackfillBatch keeps one backfill transaction short beside live
// writers: it holds row locks on at most this many typed rows.
const DefaultClockBackfillBatch = 1000

// clockBackfillTables are walked in this order.
var clockBackfillTables = []string{"observations", "events"}

// NewPgTypedRowClockBackfill builds the backfill over pool; log nil means
// slog.Default().
func NewPgTypedRowClockBackfill(pool *pgxpool.Pool, log *slog.Logger) *PgTypedRowClockBackfill {
	if log == nil {
		log = slog.Default()
	}
	return &PgTypedRowClockBackfill{pool: pool, log: log}
}

// ClockBackfillStep is what one batch did.
type ClockBackfillStep struct {
	Table   string
	Scanned int  // rows the batch walked (pending or not)
	Filled  int  // pending rows it filled
	Done    bool // the table has no rows past the cursor: finished
	// Finished is true only on the call that found the end (Done is also true
	// on every later call).
	Finished bool
	Total    int64 // filled rows over every batch so far
}

// typedRowRefPattern is ParseRevisionQualifiedRef (domain/events.go) as a
// Postgres regular expression: group 2 the mapping revision (1-9 digits),
// group 4 the source revision. The greedy base makes the LAST "@r" the
// qualifier, as strings.LastIndex does there; a revision of 0 is refused by
// the CASE below, as there.
const typedRowRefPattern = `^(.+)@r([0-9]{1,9})(#(.+))?$`

// Step backfills one batch of table ("observations" or "events") and reports
// it. A table already finished reports Done without touching it.
func (b *PgTypedRowClockBackfill) Step(ctx context.Context, table string) (ClockBackfillStep, error) {
	var keyCast string
	switch table {
	case "observations":
		keyCast = "::text::bigint"
	case "events":
		keyCast = ""
	default:
		return ClockBackfillStep{}, fmt.Errorf("clock backfill: unknown table %q", table)
	}
	batch := b.BatchSize
	if batch <= 0 {
		batch = DefaultClockBackfillBatch
	}
	step := ClockBackfillStep{Table: table}
	err := pgx.BeginFunc(ctx, b.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO typed_row_clock_backfill (table_name) VALUES ($1)
			ON CONFLICT (table_name) DO NOTHING`, table); err != nil {
			return err
		}
		var cursor string
		var doneAt *time.Time
		// FOR UPDATE: two kernels on one database never walk the same batch.
		if err := tx.QueryRow(ctx, `SELECT cursor, done_at, rows_done FROM typed_row_clock_backfill
			WHERE table_name = $1 FOR UPDATE`, table).Scan(&cursor, &doneAt, &step.Total); err != nil {
			return err
		}
		if doneAt != nil {
			step.Done = true
			return nil
		}
		// No pending row left means nothing is owed: finish without the batch
		// statement. On a schema at 0080 or later this is always the case (0079
		// filled every clock and no new row is ever pending), so a missing or
		// unfinished progress row never makes the kernel parse the dropped
		// source_ref (ENG-2580).
		var anyPending bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM `+table+`
			WHERE clocks_backfill_pending)`).Scan(&anyPending); err != nil {
			return err
		}
		if !anyPending {
			step.Done, step.Finished = true, true
			_, err := tx.Exec(ctx, `UPDATE typed_row_clock_backfill
				SET done_at = now(), updated_at = now() WHERE table_name = $1`, table)
			return err
		}
		// The first batch starts before every key: '' for text ids, 0 for the
		// identity ids (which start at 1).
		start := any(cursor)
		if keyCast != "" && cursor == "" {
			start = "0"
		}
		// partKey joins the partitioned observations on its whole primary key
		// (id, occurred_at); events' primary key is id alone.
		partKey, partCol := "", ""
		if table == "observations" {
			partKey, partCol = " AND t.occurred_at = b.occurred_at", ", occurred_at"
		}
		var last *string
		err := tx.QueryRow(ctx, `
			WITH b AS (
				SELECT id`+partCol+`, clocks_backfill_pending AS pending,
					regexp_match(source_ref, '`+typedRowRefPattern+`') AS m
				FROM `+table+` WHERE id > $1`+keyCast+` ORDER BY id LIMIT $2
			), u AS (
				UPDATE `+table+` t SET
					mapping_revision = CASE WHEN b.m IS NOT NULL AND b.m[2]::int > 0 THEN b.m[2]::int END,
					source_revision  = CASE WHEN b.m IS NOT NULL AND b.m[2]::int > 0 THEN b.m[4] END,
					learned_at = (SELECT ev.ingested_at FROM evidence ev WHERE ev.id = t.evidence_id),
					clocks_backfill_pending = false
				FROM b
				WHERE b.pending AND t.id = b.id`+partKey+`
				RETURNING 1
			)
			SELECT (SELECT max(id)::text FROM b), (SELECT count(*) FROM b), (SELECT count(*) FROM u)`,
			start, batch).Scan(&last, &step.Scanned, &step.Filled)
		if err != nil {
			return err
		}
		step.Total += int64(step.Filled)
		if last == nil {
			step.Done, step.Finished = true, true
			_, err = tx.Exec(ctx, `UPDATE typed_row_clock_backfill
				SET done_at = now(), updated_at = now() WHERE table_name = $1`, table)
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE typed_row_clock_backfill
			SET cursor = $2, rows_done = $3, updated_at = now() WHERE table_name = $1`,
			table, *last, step.Total)
		return err
	})
	if err != nil {
		return ClockBackfillStep{}, fmt.Errorf("clock backfill %s: %w", table, err)
	}
	return step, nil
}

// RunToCompletion backfills every table until each is done, or until ctx ends
// or a batch fails (returned; the cursor keeps every committed batch).
func (b *PgTypedRowClockBackfill) RunToCompletion(ctx context.Context) error {
	for _, table := range clockBackfillTables {
		for {
			step, err := b.Step(ctx, table)
			if err != nil {
				return err
			}
			if step.Done {
				if step.Finished {
					b.log.Info("ADR-0161 D11: typed-row clock backfill finished", "table", table, "rows_filled", step.Total)
				}
				break
			}
		}
	}
	return nil
}

// Run is the kernel's background owner of the backfill: it runs to completion
// and returns, retrying a failed batch after RetryAfter, and stops when ctx
// ends. Started once at boot (app.startTypedRowClockBackfill); a finished
// database costs it two short reads.
func (b *PgTypedRowClockBackfill) Run(ctx context.Context) {
	wait := b.RetryAfter
	if wait <= 0 {
		wait = time.Minute
	}
	for {
		err := b.RunToCompletion(ctx)
		if err == nil || ctx.Err() != nil {
			return
		}
		if errors.Is(err, context.Canceled) {
			return
		}
		b.log.Warn("ADR-0161 D11: typed-row clock backfill batch failed; resuming after a pause", "err", err, "retry_after", wait)
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}
