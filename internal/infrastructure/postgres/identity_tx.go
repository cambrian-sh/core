package postgres

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/jackc/pgx/v5"

	"github.com/cambrian-sh/core/domain"
)

// The identity plane inside a typed-row transaction (ENG-2435): the bulk
// history path writes a chunk's links in the transaction that merges its rows
// and mints, so a chunk's rows, handles and assertions commit or roll back
// together. Every decision is PgLinkStore's own (prepareLink,
// checkSingleValued, insertLinkSQL) and every read PgEntityStore's
// (getEntity, resolveEntityByLocal) — this file only binds them to the
// transaction; it judges nothing itself.

// errNotKernelLinkStore refuses a LinkStore whose declarations this package
// cannot read: the refusals live in PgLinkStore and are not re-implemented.
var errNotKernelLinkStore = errors.New("typed-row tx identity: links must be the kernel's link store")

// Identity binds the identity plane to the transaction.
func (t *pgTypedRowTx) Identity(links domain.LinkStore) (domain.IdentityTx, error) {
	ls, ok := links.(*PgLinkStore)
	if !ok || ls == nil {
		return nil, fmt.Errorf("%w (got %T)", errNotKernelLinkStore, links)
	}
	return &pgIdentityTx{tx: t.tx, links: ls}, nil
}

type pgIdentityTx struct {
	tx    pgx.Tx
	links *PgLinkStore
}

var _ domain.IdentityTx = (*pgIdentityTx)(nil)

func (i *pgIdentityTx) GetEntity(ctx context.Context, namespace, id string) (domain.Entity, bool, error) {
	return getEntity(ctx, i.tx, namespace, id)
}

func (i *pgIdentityTx) ResolveEntityByLocal(ctx context.Context, namespace, local string, limit int) ([]domain.Entity, error) {
	return resolveEntityByLocal(ctx, i.tx, namespace, local, limit)
}

// PutLinks writes links in order as PutLink writes one. Links of a
// single-valued verb in the confirmed state run one at a time — each must see
// the earlier ones to apply cardinality "one" as successive PutLinks would —
// after their advisory locks were taken in one sorted pass (two chunks then
// cannot deadlock on them; every chunk took its object locks before). Every
// other link is queued into one batch of the same insert statement: nothing
// reads them before the commit, and links_dedup makes the order of identical
// rows irrelevant.
func (i *pgIdentityTx) PutLinks(ctx context.Context, links []domain.Link) ([]bool, []error, error) {
	created := make([]bool, len(links))
	errs := make([]error, len(links))
	type prepared struct {
		at   int
		reg  *domain.RelationRegistry
		link domain.Link
		args []any
	}
	var single, plain []prepared
	var lockKeys []int64
	for at, l := range links {
		reg, pl, err := i.links.prepareLink(l)
		if err != nil {
			errs[at] = err
			continue
		}
		args, err := insertLinkArgs(pl, reg.Version())
		if err != nil {
			errs[at] = err
			continue
		}
		p := prepared{at: at, reg: reg, link: pl, args: args}
		if needsSingleValuedCheck(reg, pl) {
			single = append(single, p)
			lockKeys = append(lockKeys, singleValuedLockKey(pl))
		} else {
			plain = append(plain, p)
		}
	}
	if len(lockKeys) > 0 {
		sort.Slice(lockKeys, func(a, b int) bool { return lockKeys[a] < lockKeys[b] })
		if _, err := i.tx.Exec(ctx, `SELECT count(pg_advisory_xact_lock(k))
			FROM (SELECT k FROM unnest($1::bigint[]) WITH ORDINALITY AS u(k, o) ORDER BY o) s`, lockKeys); err != nil {
			return nil, nil, fmt.Errorf("link put: cardinality locks: %w", err)
		}
	}
	for _, p := range single {
		if err := checkSingleValued(ctx, i.tx, p.reg, p.link); err != nil {
			if errors.Is(err, domain.ErrLinkRefused) {
				errs[p.at] = err
				continue
			}
			return nil, nil, err
		}
		tag, err := i.tx.Exec(ctx, insertLinkSQL, p.args...)
		if err != nil {
			return nil, nil, fmt.Errorf("link put: %w", err)
		}
		created[p.at] = tag.RowsAffected() == 1
	}
	if len(plain) == 0 {
		return created, errs, nil
	}
	b := &pgx.Batch{}
	for _, p := range plain {
		b.Queue(insertLinkSQL, p.args...)
	}
	res := i.tx.SendBatch(ctx, b)
	for _, p := range plain {
		tag, err := res.Exec()
		if err != nil {
			_ = res.Close() // the statement's error is the one to report
			return nil, nil, fmt.Errorf("link put: %w", err)
		}
		created[p.at] = tag.RowsAffected() == 1
	}
	if err := res.Close(); err != nil {
		return nil, nil, fmt.Errorf("link put: %w", err)
	}
	return created, errs, nil
}
