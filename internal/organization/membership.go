package organization

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

const membershipSelect = `SELECT m.id::text,m.node_id::text,m.identity_id::text,m.is_primary,m.valid_from,m.valid_until,m.revision,m.updated_at,
 m.valid_from<=$3 AND (m.valid_until IS NULL OR m.valid_until>$3) AND i.id IS NOT NULL AND i.created_at<=$3 AND i.disabled_at IS NULL
 FROM configuration.reporting_memberships m LEFT JOIN identity.organization_subjects i ON i.id=m.identity_id::text AND i.tenant_id=m.tenant_id::text `

func scanMembership(row pgx.Row) (Membership, error) {
	var m Membership
	err := row.Scan(&m.ID, &m.NodeID, &m.IdentityID, &m.IsPrimary, &m.ValidFrom, &m.ValidUntil, &m.Revision, &m.UpdatedAt, &m.Active)
	if err == pgx.ErrNoRows {
		return m, ErrNotFound
	}
	return m, err
}

func (s *Service) assignMember(ctx context.Context, tx pgx.Tx, a Authorization, target string, raw []byte, now time.Time) error {
	var v MembershipInput
	if !decode(raw, &v) || v.ID != target || !validID(v.NodeID) || !validID(v.IdentityID) {
		return ErrInvalid
	}
	if v.ValidFrom.IsZero() {
		v.ValidFrom = now
	}
	v.ValidFrom = v.ValidFrom.UTC()
	if v.ValidUntil != nil {
		u := v.ValidUntil.UTC()
		v.ValidUntil = &u
		if !u.After(v.ValidFrom) {
			return ErrInvalid
		}
	}
	primary := true
	if v.IsPrimary != nil {
		primary = *v.IsPrimary
	}
	if _, err := getReporting(ctx, tx, a.TenantID, a.Country, v.NodeID); err != nil {
		return err
	}
	var created time.Time
	err := tx.QueryRow(ctx, `SELECT created_at FROM identity.organization_subjects WHERE id=$1 AND tenant_id=$2 AND disabled_at IS NULL`, v.IdentityID, a.TenantID).Scan(&created)
	if err == pgx.ErrNoRows {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if v.ValidFrom.Before(created) {
		return ErrInvalid
	}
	var overlaps bool
	err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM configuration.reporting_memberships WHERE tenant_id=$1 AND country=$2 AND identity_id=$3
 AND (node_id=$4 OR (is_primary AND $5)) AND (valid_until IS NULL OR valid_until>valid_from) AND valid_from<COALESCE($7::timestamptz,'infinity'::timestamptz)
 AND COALESCE(valid_until,'infinity'::timestamptz)>$6)`, a.TenantID, a.Country, v.IdentityID, v.NodeID, primary, v.ValidFrom, v.ValidUntil).Scan(&overlaps)
	if err != nil {
		return err
	}
	if overlaps {
		return ErrConflict
	}
	_, err = tx.Exec(ctx, `INSERT INTO configuration.reporting_memberships(id,tenant_id,country,node_id,identity_id,is_primary,valid_from,valid_until,created_at,updated_at)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$9)`, target, a.TenantID, a.Country, v.NodeID, v.IdentityID, primary, v.ValidFrom, v.ValidUntil, now)
	return err
}

func (s *Service) endMember(ctx context.Context, tx pgx.Tx, a Authorization, target string, raw []byte, now time.Time) error {
	var v MembershipEnd
	if !decode(raw, &v) || v.MembershipID != target || v.ExpectedRevision < 1 {
		return ErrInvalid
	}
	if v.ValidUntil.IsZero() {
		v.ValidUntil = now
	}
	v.ValidUntil = v.ValidUntil.UTC()
	old, err := scanMembership(tx.QueryRow(ctx, membershipSelect+`WHERE m.tenant_id=$1 AND m.country=$2 AND m.id=$4`, a.TenantID, a.Country, now, target))
	if err != nil {
		return err
	}
	if old.Revision != v.ExpectedRevision || v.ValidUntil.Before(now) || v.ValidUntil.Before(old.ValidFrom) || old.ValidUntil != nil && !v.ValidUntil.Before(*old.ValidUntil) {
		return ErrConflict
	}
	if err = saveHistory(ctx, tx, a, "MEMBERSHIP", old.ID, a.Country, old.Revision, old, now); err != nil {
		return err
	}
	result, err := tx.Exec(ctx, `UPDATE configuration.reporting_memberships SET valid_until=$4,revision=revision+1,updated_at=$5 WHERE tenant_id=$1 AND country=$2 AND id=$3 AND revision=$6`, a.TenantID, a.Country, target, v.ValidUntil, now, v.ExpectedRevision)
	if err != nil {
		return err
	}
	if result.RowsAffected() != 1 {
		return ErrConflict
	}
	return nil
}
