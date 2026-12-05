package organization

import (
	"context"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const reportingSelect = `SELECT id::text,COALESCE(parent_id::text,''),country,level,role_code,geography_id::text,name,direction,division_number,revision,updated_at FROM configuration.reporting_nodes `

func scanReporting(row pgx.Row) (ReportingNode, error) {
	var n ReportingNode
	err := row.Scan(&n.ID, &n.ParentID, &n.Country, &n.Level, &n.RoleCode, &n.GeographyID, &n.Name, &n.Direction, &n.DivisionNumber, &n.Revision, &n.UpdatedAt)
	if err == pgx.ErrNoRows {
		return n, ErrNotFound
	}
	if err == nil {
		roles := RoleDefinitions()
		if n.Level < 1 || n.Level > len(roles) || n.RoleCode != roles[n.Level-1].Code {
			return n, ErrIncomplete
		}
		n.RoleTitle = roles[n.Level-1].Title
	}
	return n, err
}
func getReporting(ctx context.Context, q queryRow, tenant, country, id string) (ReportingNode, error) {
	return scanReporting(q.QueryRow(ctx, reportingSelect+`WHERE tenant_id=$1 AND country=$2 AND id=$3`, tenant, country, id))
}

func reportingShape(v ReportingInput) bool {
	if v.Level < 1 || v.Level > 12 || !validName(v.Name) || !validID(v.GeographyID) || (v.Level == 1) != (v.ParentID == "") {
		return false
	}
	if v.Level > 1 && !validID(v.ParentID) {
		return false
	}
	if v.Level == 2 || v.Level == 6 {
		if v.Direction != "N" && v.Direction != "E" && v.Direction != "W" && v.Direction != "S" {
			return false
		}
	} else if v.Direction != "" {
		return false
	}
	if v.Level == 4 {
		return v.DivisionNumber >= 1 && v.DivisionNumber <= 4
	}
	return v.DivisionNumber == 0
}

func reportingGeography(level int, g Geography, country string) bool {
	if g.Country != country || g.Kind == "HQ" {
		return false
	}
	switch level {
	case 1, 2:
		return g.Kind == "COUNTRY"
	case 3:
		return g.Kind == "STATE"
	case 5, 11, 12:
		return g.Kind == "CITY"
	default:
		return true
	}
}

func (s *Service) createReporting(ctx context.Context, tx pgx.Tx, a Authorization, target string, raw []byte, now time.Time) error {
	var v ReportingInput
	if !decode(raw, &v) || v.ID != target {
		return ErrInvalid
	}
	v.Name = strings.TrimSpace(v.Name)
	v.Direction = strings.ToUpper(strings.TrimSpace(v.Direction))
	if !reportingShape(v) {
		return ErrInvalid
	}
	geo, err := getGeography(ctx, tx, a.TenantID, a.Country, v.GeographyID)
	if err != nil {
		return err
	}
	if !reportingGeography(v.Level, geo, a.Country) {
		return ErrConflict
	}
	if v.Level > 1 {
		parent, e := getReporting(ctx, tx, a.TenantID, a.Country, v.ParentID)
		if e != nil {
			return e
		}
		if parent.Level != v.Level-1 {
			return ErrConflict
		}
	}
	role := RoleDefinitions()[v.Level-1]
	_, err = tx.Exec(ctx, `INSERT INTO configuration.reporting_nodes(id,tenant_id,country,parent_id,level,role_code,geography_id,name,direction,division_number,created_at,updated_at)
 VALUES($1,$2,$3,NULLIF($4,'')::uuid,$5,$6,$7,$8,$9,$10,$11,$11)`, target, a.TenantID, a.Country, v.ParentID, v.Level, role.Code, v.GeographyID, v.Name, v.Direction, v.DivisionNumber, now)
	return err
}

func (s *Service) updateReporting(ctx context.Context, tx pgx.Tx, a Authorization, target string, raw []byte, now time.Time) error {
	var v ReportingUpdate
	if !decode(raw, &v) || v.NodeID != target || v.ExpectedRevision < 1 || !validID(v.GeographyID) {
		return ErrInvalid
	}
	v.Name = strings.TrimSpace(v.Name)
	if !validName(v.Name) {
		return ErrInvalid
	}
	old, err := getReporting(ctx, tx, a.TenantID, a.Country, target)
	if err != nil {
		return err
	}
	if old.Revision != v.ExpectedRevision {
		return ErrConflict
	}
	geo, err := getGeography(ctx, tx, a.TenantID, a.Country, v.GeographyID)
	if err != nil {
		return err
	}
	if !reportingGeography(old.Level, geo, a.Country) {
		return ErrConflict
	}
	if err = saveHistory(ctx, tx, a, "REPORTING_NODE", old.ID, old.Country, old.Revision, old, now); err != nil {
		return err
	}
	result, err := tx.Exec(ctx, `UPDATE configuration.reporting_nodes SET name=$4,geography_id=$5,revision=revision+1,updated_at=$6 WHERE tenant_id=$1 AND country=$2 AND id=$3 AND revision=$7`, a.TenantID, a.Country, target, v.Name, v.GeographyID, now, v.ExpectedRevision)
	if err != nil {
		return err
	}
	if result.RowsAffected() != 1 {
		return ErrConflict
	}
	return nil
}

func (s *Service) reparentReporting(ctx context.Context, tx pgx.Tx, a Authorization, target string, raw []byte, now time.Time) error {
	var v ReparentInput
	if !decode(raw, &v) || v.NodeID != target || v.ExpectedRevision < 1 || !validID(v.ParentID) || v.ParentID == target {
		return ErrInvalid
	}
	old, err := getReporting(ctx, tx, a.TenantID, a.Country, target)
	if err != nil {
		return err
	}
	if old.Level == 1 || old.Revision != v.ExpectedRevision || old.ParentID == v.ParentID {
		return ErrConflict
	}
	parent, err := getReporting(ctx, tx, a.TenantID, a.Country, v.ParentID)
	if err != nil {
		return err
	}
	if parent.Level != old.Level-1 {
		return ErrConflict
	}
	if err = saveHistory(ctx, tx, a, "REPORTING_NODE", old.ID, old.Country, old.Revision, old, now); err != nil {
		return err
	}
	result, err := tx.Exec(ctx, `UPDATE configuration.reporting_nodes SET parent_id=$4,revision=revision+1,updated_at=$5 WHERE tenant_id=$1 AND country=$2 AND id=$3 AND revision=$6`, a.TenantID, a.Country, target, v.ParentID, now, v.ExpectedRevision)
	if err != nil {
		return err
	}
	if result.RowsAffected() != 1 {
		return ErrConflict
	}
	return nil
}
