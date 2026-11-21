package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cambrian-sh/core/domain"
)

// PgApprovalStore is the durable domain.ApprovalStore over the 0033_approvals
// tables (ADR-0142 D11). Schema comes from the migration runner; this adapter
// never creates tables. Approval answers are compare-and-set on state, so two
// surfaces answering at once cannot both win.
type PgApprovalStore struct {
	pool *pgxpool.Pool
}

var _ domain.ApprovalStore = (*PgApprovalStore)(nil)

// NewPgApprovalStore wraps the shared pool.
func NewPgApprovalStore(pool *pgxpool.Pool) *PgApprovalStore { return &PgApprovalStore{pool: pool} }

// Ready reports whether the 0033 tables exist.
func (s *PgApprovalStore) Ready(ctx context.Context) bool {
	var n int
	err := s.pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.tables WHERE table_name IN ('approvals','standing_approvals')`).Scan(&n)
	return err == nil && n == 2
}

type ruleJSON struct {
	Kind  string `json:"kind"`
	Value string `json:"value,omitempty"`
}

func apprEncodeRules(rs []domain.ApprovalRule) []byte {
	out := make([]ruleJSON, 0, len(rs))
	for _, r := range rs {
		out = append(out, ruleJSON{Kind: string(r.Kind), Value: r.Value})
	}
	b, _ := json.Marshal(out)
	return b
}

func apprDecodeRules(b []byte) []domain.ApprovalRule {
	var in []ruleJSON
	if err := json.Unmarshal(b, &in); err != nil {
		return nil
	}
	out := make([]domain.ApprovalRule, 0, len(in))
	for _, r := range in {
		out = append(out, domain.ApprovalRule{Kind: domain.ApprovalRuleKind(r.Kind), Value: r.Value})
	}
	return out
}

func apprEncodeStrings(xs []string) []byte {
	if xs == nil {
		xs = []string{}
	}
	b, _ := json.Marshal(xs)
	return b
}

func apprDecodeStrings(b []byte) []string {
	var out []string
	_ = json.Unmarshal(b, &out)
	return out
}

func apprNullTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}

func apprFromNullTime(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return *t
}

const approvalCols = `id, natural_key, round, kind, action_class, resource, scope, agent_id, tool_name, args_preview,
	object, machine, candidates, beneficiary_id, beneficiary_kind, conversation_id, task_id, session_id, rules,
	allow_standing, never_self, async, state, raised_at, expires_at, resolved_at, resolved_by, choice, standing_id,
	detail, consumed, intent, duplicate_notice, binding`

func approvalArgs(it domain.ApprovalItem) []any {
	return []any{it.ID, it.NaturalKey, it.Round, it.Kind, it.ActionClass, it.Resource, it.Scope, it.AgentID,
		it.ToolName, it.ArgsPreview, it.Object, it.Machine, apprEncodeStrings(it.Candidates), it.Beneficiary.ID,
		string(it.Beneficiary.Kind), it.ConversationID, it.TaskID, it.SessionID, apprEncodeRules(it.Rules),
		it.AllowStanding, it.NeverSelf, it.Async, string(it.State), it.RaisedAt.UTC(), apprNullTime(it.ExpiresAt),
		apprNullTime(it.ResolvedAt), it.ResolvedBy, it.Choice, it.StandingID, it.Detail, it.Consumed,
		apprEncodeIntent(it.Intent), it.DuplicateNotice, apprEncodeJSON(it.Binding)}
}

// apprEncodeJSON is a nullable JSONB column (0090 binding, mandate): JSON
// text, or NULL for a nil pointer.
func apprEncodeJSON[T any](v *T) *string {
	if v == nil {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil // plain structs of strings, numbers and times always marshal
	}
	s := string(b)
	return &s
}

// apprDecodeJSON reads a nullable JSONB column back; an unreadable value is
// an error, never a silent nil (AGENTS.md §3.2): a nil binding would make a
// bound approval read as unbound.
func apprDecodeJSON[T any](s *string, what string) (*T, error) {
	if s == nil || *s == "" {
		return nil, nil
	}
	var v T
	if err := json.Unmarshal([]byte(*s), &v); err != nil {
		return nil, fmt.Errorf("approvals: %s: %w", what, err)
	}
	return &v, nil
}

// apprEncodeIntent is the 0059 intent column: JSON text, or NULL.
func apprEncodeIntent(in *domain.ApprovalIntent) *string {
	if in == nil {
		return nil
	}
	b, err := json.Marshal(in)
	if err != nil {
		return nil // strings and raw JSON always marshal
	}
	s := string(b)
	return &s
}

func apprDecodeIntent(s *string) (*domain.ApprovalIntent, error) {
	if s == nil || *s == "" {
		return nil, nil
	}
	var in domain.ApprovalIntent
	if err := json.Unmarshal([]byte(*s), &in); err != nil {
		return nil, fmt.Errorf("approvals: intent: %w", err)
	}
	return &in, nil
}

func scanApproval(row pgx.Row) (domain.ApprovalItem, error) {
	var it domain.ApprovalItem
	var cands, rules []byte
	var benKind, state string
	var expires, resolved *time.Time
	var intent, binding *string
	err := row.Scan(&it.ID, &it.NaturalKey, &it.Round, &it.Kind, &it.ActionClass, &it.Resource, &it.Scope,
		&it.AgentID, &it.ToolName, &it.ArgsPreview, &it.Object, &it.Machine, &cands, &it.Beneficiary.ID, &benKind,
		&it.ConversationID, &it.TaskID, &it.SessionID, &rules, &it.AllowStanding, &it.NeverSelf, &it.Async, &state,
		&it.RaisedAt, &expires, &resolved, &it.ResolvedBy, &it.Choice, &it.StandingID, &it.Detail, &it.Consumed, &intent,
		&it.DuplicateNotice, &binding)
	if err != nil {
		return it, err
	}
	// An unreadable intent is an error, not a silent nil (AGENTS.md §3.2): a
	// nil intent would refuse the approve, so say why instead.
	if it.Intent, err = apprDecodeIntent(intent); err != nil {
		return it, err
	}
	if it.Binding, err = apprDecodeJSON[domain.ApprovalBinding](binding, "binding"); err != nil {
		return it, err
	}
	it.Beneficiary.Kind = domain.PrincipalKind(benKind)
	it.Candidates = apprDecodeStrings(cands)
	it.Rules = apprDecodeRules(rules)
	it.State = domain.ApprovalState(state)
	it.ExpiresAt, it.ResolvedAt = apprFromNullTime(expires), apprFromNullTime(resolved)
	return it, nil
}

// PutApproval upserts one item.
func (s *PgApprovalStore) PutApproval(ctx context.Context, it domain.ApprovalItem) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO approvals (`+approvalCols+`)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27,$28,$29,$30,$31,$32,$33,$34)
		ON CONFLICT (id) DO UPDATE SET
			kind = EXCLUDED.kind, action_class = EXCLUDED.action_class, resource = EXCLUDED.resource,
			scope = EXCLUDED.scope, agent_id = EXCLUDED.agent_id, tool_name = EXCLUDED.tool_name,
			args_preview = EXCLUDED.args_preview, object = EXCLUDED.object, machine = EXCLUDED.machine,
			candidates = EXCLUDED.candidates, beneficiary_id = EXCLUDED.beneficiary_id,
			beneficiary_kind = EXCLUDED.beneficiary_kind, conversation_id = EXCLUDED.conversation_id,
			task_id = EXCLUDED.task_id, session_id = EXCLUDED.session_id, rules = EXCLUDED.rules,
			allow_standing = EXCLUDED.allow_standing, never_self = EXCLUDED.never_self, async = EXCLUDED.async,
			state = EXCLUDED.state, raised_at = EXCLUDED.raised_at, expires_at = EXCLUDED.expires_at,
			resolved_at = EXCLUDED.resolved_at, resolved_by = EXCLUDED.resolved_by, choice = EXCLUDED.choice,
			standing_id = EXCLUDED.standing_id, detail = EXCLUDED.detail, consumed = EXCLUDED.consumed,
			intent = EXCLUDED.intent, duplicate_notice = EXCLUDED.duplicate_notice, binding = EXCLUDED.binding`,
		approvalArgs(it)...)
	if err != nil {
		return fmt.Errorf("approvals: put: %w", err)
	}
	return nil
}

// ResolveApproval CASes a pending item to its terminal state.
//
// The winning answer writes the approval's ontology change event in the same
// transaction (ADR-0168 D1): object = the approval id, kind "approval",
// logical source "approvals". A lost compare-and-set writes none.
func (s *PgApprovalStore) ResolveApproval(ctx context.Context, it domain.ApprovalItem) (bool, error) {
	won := false
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE approvals SET state = $2, resolved_at = $3, resolved_by = $4, choice = $5,
			standing_id = $6, detail = $7, consumed = $8, intent = $9 WHERE id = $1 AND state = 'pending'`,
			it.ID, string(it.State), apprNullTime(it.ResolvedAt), it.ResolvedBy, it.Choice, it.StandingID, it.Detail, it.Consumed,
			apprEncodeIntent(it.Intent))
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return nil
		}
		won = true
		at := it.ResolvedAt
		if at.IsZero() {
			at = time.Now().UTC()
		}
		return insertOntologyEvents(ctx, tx, []domain.OntologyChangeEvent{{
			Key:               domain.OntologyEventKey("approval", it.ID, string(it.State)),
			ObjectID:          it.ID,
			Kind:              domain.OntologyKindApproval,
			ChangedProperties: []string{"state"},
			LogicalSource:     domain.OntologySourceApprovals,
			Origin:            domain.OntologyOriginLive,
			EventTime:         at,
			LearnedAt:         at,
		}})
	})
	if err != nil {
		return false, fmt.Errorf("approvals: resolve: %w", err)
	}
	if won {
		return true, nil
	}
	var exists bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM approvals WHERE id = $1)`, it.ID).Scan(&exists); err != nil {
		return false, fmt.Errorf("approvals: resolve: %w", err)
	}
	if !exists {
		return false, domain.ErrApprovalNotFound
	}
	return false, nil
}

// MarkConsumed records that a requester took a decided item.
func (s *PgApprovalStore) MarkConsumed(ctx context.Context, id string) error {
	tag, err := s.pool.Exec(ctx, `UPDATE approvals SET consumed = TRUE WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("approvals: consume: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrApprovalNotFound
	}
	return nil
}

// GetApproval reads one item.
func (s *PgApprovalStore) GetApproval(ctx context.Context, id string) (domain.ApprovalItem, error) {
	it, err := scanApproval(s.pool.QueryRow(ctx, `SELECT `+approvalCols+` FROM approvals WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ApprovalItem{}, domain.ErrApprovalNotFound
	}
	if err != nil {
		return domain.ApprovalItem{}, fmt.Errorf("approvals: get: %w", err)
	}
	return it, nil
}

// LatestByKey reads the highest round of a natural key.
func (s *PgApprovalStore) LatestByKey(ctx context.Context, key string) (domain.ApprovalItem, bool, error) {
	it, err := scanApproval(s.pool.QueryRow(ctx, `SELECT `+approvalCols+` FROM approvals WHERE natural_key = $1 ORDER BY round DESC LIMIT 1`, key))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ApprovalItem{}, false, nil
	}
	if err != nil {
		return domain.ApprovalItem{}, false, fmt.Errorf("approvals: latest: %w", err)
	}
	return it, true, nil
}

// ListApprovals lists items, newest first.
func (s *PgApprovalStore) ListApprovals(ctx context.Context, q domain.ApprovalQuery) ([]domain.ApprovalItem, error) {
	states := make([]string, 0, len(q.States))
	for _, st := range q.States {
		states = append(states, string(st))
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 1000
	}
	rows, err := s.pool.Query(ctx, `SELECT `+approvalCols+` FROM approvals
		WHERE (cardinality($1::text[]) = 0 OR state = ANY($1::text[]))
		  AND (NOT $3 OR intent IS NOT NULL)
		ORDER BY raised_at DESC, id LIMIT $2`, states, limit, q.WithIntent)
	if err != nil {
		return nil, fmt.Errorf("approvals: list: %w", err)
	}
	defer rows.Close()
	var out []domain.ApprovalItem
	for rows.Next() {
		it, err := scanApproval(rows)
		if err != nil {
			return nil, fmt.Errorf("approvals: list: scan: %w", err)
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

const standingCols = `id, action_class, resource, scope, beneficiary_id, beneficiary_kind, granted_by_id, granted_by_kind,
	granted_by_roles, granted_at, expires_at, revoked_at, revoked_by, reason, from_approval, last_used_at, use_count, mandate`

func scanStanding(row pgx.Row) (domain.StandingApproval, error) {
	var s domain.StandingApproval
	var benKind, gbKind string
	var roles []byte
	var expires, revoked, used *time.Time
	var mandate *string
	err := row.Scan(&s.ID, &s.ActionClass, &s.Resource, &s.Scope, &s.Beneficiary.ID, &benKind, &s.GrantedBy.Principal.ID,
		&gbKind, &roles, &s.GrantedAt, &expires, &revoked, &s.RevokedBy, &s.Reason, &s.FromApproval, &used, &s.UseCount, &mandate)
	if err != nil {
		return s, err
	}
	if s.Mandate, err = apprDecodeJSON[domain.ActionMandate](mandate, "mandate"); err != nil {
		return s, err
	}
	s.Beneficiary.Kind = domain.PrincipalKind(benKind)
	s.GrantedBy.Principal.Kind = domain.PrincipalKind(gbKind)
	s.GrantedBy.Roles = apprDecodeStrings(roles)
	s.ExpiresAt, s.RevokedAt, s.LastUsedAt = apprFromNullTime(expires), apprFromNullTime(revoked), apprFromNullTime(used)
	return s, nil
}

// PutStanding upserts a standing approval.
func (s *PgApprovalStore) PutStanding(ctx context.Context, st domain.StandingApproval) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO standing_approvals (`+standingCols+`)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18)
		ON CONFLICT (id) DO UPDATE SET
			beneficiary_id = EXCLUDED.beneficiary_id, beneficiary_kind = EXCLUDED.beneficiary_kind,
			granted_by_id = EXCLUDED.granted_by_id, granted_by_kind = EXCLUDED.granted_by_kind,
			granted_by_roles = EXCLUDED.granted_by_roles, granted_at = EXCLUDED.granted_at,
			expires_at = EXCLUDED.expires_at, revoked_at = EXCLUDED.revoked_at, revoked_by = EXCLUDED.revoked_by,
			reason = EXCLUDED.reason, from_approval = EXCLUDED.from_approval, last_used_at = EXCLUDED.last_used_at,
			use_count = EXCLUDED.use_count, mandate = EXCLUDED.mandate`,
		st.ID, st.ActionClass, st.Resource, st.Scope, st.Beneficiary.ID, string(st.Beneficiary.Kind),
		st.GrantedBy.Principal.ID, string(st.GrantedBy.Principal.Kind), apprEncodeStrings(st.GrantedBy.Roles),
		st.GrantedAt.UTC(), apprNullTime(st.ExpiresAt), apprNullTime(st.RevokedAt), st.RevokedBy, st.Reason,
		st.FromApproval, apprNullTime(st.LastUsedAt), st.UseCount, apprEncodeJSON(st.Mandate))
	if err != nil {
		return fmt.Errorf("approvals: put standing: %w", err)
	}
	return nil
}

// GetStanding reads one standing approval.
func (s *PgApprovalStore) GetStanding(ctx context.Context, id string) (domain.StandingApproval, error) {
	st, err := scanStanding(s.pool.QueryRow(ctx, `SELECT `+standingCols+` FROM standing_approvals WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.StandingApproval{}, domain.ErrStandingNotFound
	}
	if err != nil {
		return domain.StandingApproval{}, fmt.Errorf("approvals: get standing: %w", err)
	}
	return st, nil
}

// ListStanding lists standing approvals.
func (s *PgApprovalStore) ListStanding(ctx context.Context, q domain.StandingQuery) ([]domain.StandingApproval, error) {
	// $3: the instant expiry is judged at (domain.StandingQuery.At); NULL = now().
	var at *time.Time
	if !q.At.IsZero() {
		t := q.At.UTC()
		at = &t
	}
	rows, err := s.pool.Query(ctx, `SELECT `+standingCols+` FROM standing_approvals
		WHERE ($1 = '' OR scope = $1)
		  AND ($2 OR (revoked_at IS NULL AND (expires_at IS NULL OR expires_at > COALESCE($3::timestamptz, now()))))
		ORDER BY id`, q.Scope, q.IncludeInactive, at)
	if err != nil {
		return nil, fmt.Errorf("approvals: list standing: %w", err)
	}
	defer rows.Close()
	var out []domain.StandingApproval
	for rows.Next() {
		st, err := scanStanding(rows)
		if err != nil {
			return nil, fmt.Errorf("approvals: list standing: scan: %w", err)
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

// ReserveStanding reserves u under the mandate of standing approval id
// (ADR-0169 D3). One transaction: the mandate row is locked FOR UPDATE — the
// lock revocation's write (PutStanding) also takes — so a reservation either
// commits before a revocation or sees it; the (standing_id, action_key) key
// makes a retry return the first reservation. domain.checkMandateReservation
// decides; this adapter only reads the inputs under the lock and writes the
// row it returns.
func (s *PgApprovalStore) ReserveStanding(ctx context.Context, id string, u domain.MandateUse) (domain.StandingReservation, error) {
	var out domain.StandingReservation
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		st, err := scanStanding(tx.QueryRow(ctx, `SELECT `+standingCols+` FROM standing_approvals WHERE id = $1 FOR UPDATE`, id))
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrStandingNotFound
		}
		if err != nil {
			return fmt.Errorf("approvals: reserve: read mandate: %w", err)
		}
		var prior *domain.StandingReservation
		var p domain.StandingReservation
		var pre []byte
		err = tx.QueryRow(ctx, `SELECT standing_id, action_key, mandate_version, cost, currency, reserved_at, preconditions
			FROM standing_reservations WHERE standing_id = $1 AND action_key = $2`, id, u.ActionKey).
			Scan(&p.StandingID, &p.ActionKey, &p.MandateVersion, &p.Cost, &p.Currency, &p.ReservedAt, &pre)
		switch {
		case err == nil:
			p.Preconditions = apprDecodeStrings(pre)
			prior = &p
		case !errors.Is(err, pgx.ErrNoRows):
			return fmt.Errorf("approvals: reserve: read reservation: %w", err)
		}
		var count int
		var total float64
		var windowStart *time.Time
		if st.Mandate != nil && st.Mandate.Window > 0 {
			t := u.At.Add(-st.Mandate.Window).UTC()
			windowStart = &t
		}
		if err := tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE $2::timestamptz IS NOT NULL AND reserved_at > $2::timestamptz),
			COALESCE(sum(cost), 0) FROM standing_reservations WHERE standing_id = $1`, id, windowStart).Scan(&count, &total); err != nil {
			return fmt.Errorf("approvals: reserve: count: %w", err)
		}
		r, fresh, err := domain.CheckMandateReservation(st, prior, count, total, u)
		if err != nil {
			return err
		}
		out = r
		if !fresh {
			return nil
		}
		if _, err := tx.Exec(ctx, `INSERT INTO standing_reservations
			(standing_id, action_key, mandate_version, cost, currency, reserved_at, preconditions)
			VALUES ($1,$2,$3,$4,$5,$6,$7)`, r.StandingID, r.ActionKey, r.MandateVersion, r.Cost, r.Currency,
			r.ReservedAt.UTC(), apprEncodeStrings(r.Preconditions)); err != nil {
			return fmt.Errorf("approvals: reserve: insert: %w", err)
		}
		return nil
	})
	if err != nil {
		return domain.StandingReservation{}, err
	}
	return out, nil
}
