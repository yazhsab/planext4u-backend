package audiences

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/jackc/pgx/v5"
)

type queryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

const groupSelect = `SELECT g.id::text,g.name,g.kind,g.enabled,g.rule,g.schedule_seconds,g.revision,g.membership_revision,g.computed_revision,
 CASE WHEN g.enabled AND g.computed_revision=g.revision AND g.last_error_code='' THEN(SELECT count(*) FROM configuration.audience_members m JOIN identity.organization_subjects i ON i.id=m.identity_id AND i.tenant_id=m.tenant_id::text AND i.disabled_at IS NULL WHERE m.audience_id=g.id AND m.tenant_id=g.tenant_id AND m.country=g.country) ELSE 0 END,
 g.last_computed_at,g.next_run_at,g.last_error_code,g.updated_at FROM configuration.audience_groups g `

func scanGroup(row interface{ Scan(...any) error }) (Audience, error) {
	var g Audience
	var rule []byte
	err := row.Scan(&g.ID, &g.Name, &g.Kind, &g.Enabled, &rule, &g.ScheduleSeconds, &g.Revision, &g.MembershipRevision, &g.ComputedRevision, &g.MemberCount, &g.LastComputedAt, &g.NextRunAt, &g.LastErrorCode, &g.UpdatedAt)
	if err != nil {
		return g, err
	}
	if g.Kind == Dynamic {
		g.Rule = &Rule{}
		if json.Unmarshal(rule, g.Rule) != nil || !validRule(g.Rule) {
			return g, ErrUnavailable
		}
	}
	return g, nil
}
func readGroup(ctx context.Context, q queryer, tenant, country, id string, lock bool) (Audience, error) {
	suffix := ""
	if lock {
		suffix = " FOR UPDATE OF g"
	}
	g, err := scanGroup(q.QueryRow(ctx, groupSelect+`WHERE g.tenant_id=$1 AND g.country=$2 AND g.id=$3`+suffix, tenant, country, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return g, ErrNotFound
	}
	return g, err
}
func (s *Service) Workspace(ctx context.Context, tenant, country string) (Workspace, error) {
	return s.List(ctx, tenant, country, "", 100)
}
func (s *Service) List(ctx context.Context, tenant, country, cursor string, limit int) (Workspace, error) {
	w := Workspace{Country: country, Items: []Audience{}, SnapshotAt: s.clock().UTC()}
	if !validScope(tenant, country) || cursor != "" && !validID(cursor) || limit < 1 || limit > 500 {
		return w, ErrInvalid
	}
	rows, err := s.pool.Query(ctx, groupSelect+`WHERE g.tenant_id=$1 AND g.country=$2 AND($3='' OR g.id>NULLIF($3,'')::uuid) ORDER BY g.id LIMIT $4`, tenant, country, cursor, limit+1)
	if err != nil {
		return w, err
	}
	defer rows.Close()
	for rows.Next() {
		g, e := scanGroup(rows)
		if e != nil {
			return w, e
		}
		w.Items = append(w.Items, g)
	}
	if err = rows.Err(); err != nil {
		return w, err
	}
	if len(w.Items) > limit {
		w.Items = w.Items[:limit]
		w.NextCursor = w.Items[limit-1].ID
	}
	return w, nil
}
func (s *Service) Members(ctx context.Context, tenant, country, id, cursor string, limit int) (MemberPage, error) {
	page := MemberPage{Items: []string{}}
	if !validScope(tenant, country) || !validID(id) || cursor != "" && !identifier.MatchString(cursor) || limit < 1 || limit > 500 {
		return page, ErrInvalid
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return page, err
	}
	defer tx.Rollback(ctx)
	g, err := readGroup(ctx, tx, tenant, country, id, false)
	if err != nil {
		return page, err
	}
	if !g.Enabled {
		return page, ErrNotFound
	}
	if g.ComputedRevision != g.Revision {
		return page, ErrConflict
	}
	if g.LastErrorCode != "" {
		return page, ErrUnavailable
	}
	page.MembershipRevision, page.ComputedRevision = g.MembershipRevision, g.ComputedRevision
	rows, err := tx.Query(ctx, `SELECT m.identity_id FROM configuration.audience_members m JOIN identity.organization_subjects i ON i.id=m.identity_id AND i.tenant_id=m.tenant_id::text AND i.disabled_at IS NULL WHERE m.tenant_id=$1 AND m.country=$2 AND m.audience_id=$3 AND m.identity_id>$4 ORDER BY m.identity_id LIMIT $5`, tenant, country, id, cursor, limit+1)
	if err != nil {
		return page, err
	}
	for rows.Next() {
		var subject string
		if err = rows.Scan(&subject); err != nil {
			rows.Close()
			return page, err
		}
		page.Items = append(page.Items, subject)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return page, err
	}
	if len(page.Items) > limit {
		page.Items = page.Items[:limit]
		page.NextCursor = page.Items[limit-1]
	}
	return page, tx.Commit(ctx)
}
