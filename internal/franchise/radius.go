package franchise

import (
	"context"
	"github.com/jackc/pgx/v5"
	"time"
)

func (s *Service) updateRadius(ctx context.Context, tx pgx.Tx, a Authorization, target string, raw []byte, now time.Time) error {
	var v struct {
		CenterID         string `json:"center_id"`
		ExpectedRevision int64  `json:"expected_revision"`
		RadiusMeters     int64  `json:"radius_meters"`
	}
	if !decode(raw, &v) || !validID(target) || target != v.CenterID || v.ExpectedRevision < 1 || v.RadiusMeters < 100 || v.RadiusMeters > 1000000 {
		return ErrInvalid
	}
	var parent string
	var revision int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(parent_id::text,''),revision FROM fulfillment.franchise_centers WHERE tenant_id=$1 AND country=$2 AND id=$3`, a.TenantID, a.Country, target).Scan(&parent, &revision); err != nil {
		return ErrConflict
	}
	if revision != v.ExpectedRevision {
		return ErrConflict
	}
	if parent != "" {
		var radius int64
		if err := tx.QueryRow(ctx, `SELECT radius_meters FROM fulfillment.franchise_centers WHERE tenant_id=$1 AND country=$2 AND id=$3`, a.TenantID, a.Country, parent).Scan(&radius); err != nil {
			return err
		}
		if v.RadiusMeters > radius {
			return ErrInvalid
		}
	}
	var largestChild int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(max(radius_meters),0) FROM fulfillment.franchise_centers WHERE tenant_id=$1 AND country=$2 AND parent_id=$3`, a.TenantID, a.Country, target).Scan(&largestChild); err != nil {
		return err
	}
	if v.RadiusMeters < largestChild {
		return ErrInvalid
	}
	result, err := tx.Exec(ctx, `UPDATE fulfillment.franchise_centers SET radius_meters=$4,revision=revision+1,updated_at=$5 WHERE tenant_id=$1 AND country=$2 AND id=$3 AND revision=$6`, a.TenantID, a.Country, target, v.RadiusMeters, now, v.ExpectedRevision)
	if err != nil {
		return err
	}
	if result.RowsAffected() != 1 {
		return ErrConflict
	}
	return nil
}
