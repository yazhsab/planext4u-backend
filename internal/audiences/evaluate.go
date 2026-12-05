package audiences

import (
	"context"
	"encoding/json"
	"github.com/jackc/pgx/v5"
	"time"
)

func validateReferences(ctx context.Context, tx pgx.Tx, tenant, country string, rule *Rule) error {
	if rule == nil {
		return nil
	}
	for _, item := range []struct{ id, query string }{{rule.GeographyID, `SELECT EXISTS(SELECT 1 FROM configuration.geography_nodes WHERE tenant_id=$1 AND (country=$2 OR kind='HQ') AND id=$3)`}, {rule.ReportingNodeID, `SELECT EXISTS(SELECT 1 FROM configuration.reporting_nodes WHERE tenant_id=$1 AND country=$2 AND id=$3)`}} {
		if item.id != "" {
			var found bool
			if err := tx.QueryRow(ctx, item.query, tenant, country, item.id).Scan(&found); err != nil {
				return err
			}
			if !found {
				return ErrInvalid
			}
		}
	}
	return nil
}

// One source query gives each generation a coherent database snapshot. Every
// recursive edge and participant/membership join repeats tenant/country scope.
const evaluateSQL = `WITH RECURSIVE geography AS(
 SELECT id FROM configuration.geography_nodes WHERE tenant_id=$1 AND (country=$2 OR kind='HQ') AND id=NULLIF($4,'')::uuid
 UNION ALL SELECT n.id FROM configuration.geography_nodes n JOIN geography p ON n.parent_id=p.id WHERE n.tenant_id=$1 AND (n.country=$2 OR n.kind='HQ')
),reporting AS(
 SELECT id FROM configuration.reporting_nodes WHERE tenant_id=$1 AND country=$2 AND id=NULLIF($5,'')::uuid
 UNION ALL SELECT n.id FROM configuration.reporting_nodes n JOIN reporting p ON n.parent_id=p.id WHERE n.tenant_id=$1 AND n.country=$2
)
SELECT p.identity_id FROM identity.participant_profiles p JOIN identity.organization_subjects i ON i.id=p.identity_id AND i.tenant_id=p.tenant_id
WHERE p.tenant_id=$1::text AND p.country=$2 AND i.disabled_at IS NULL AND i.created_at<=$3
 AND(cardinality($6::text[])=0 OR CASE WHEN $7::boolean THEN p.primary_role=ANY($6::text[]) ELSE p.roles&&$6::text[] END)
 AND(cardinality($8::text[])=0 OR p.status=ANY($8::text[])) AND p.attributes @> $9::jsonb
 AND NOT EXISTS(SELECT 1 FROM jsonb_array_elements($10::jsonb) f WHERE NOT(p.metrics ? (f->>'key'))
  OR (f->>'min' IS NOT NULL AND (p.metrics->>(f->>'key'))::numeric<(f->>'min')::numeric)
  OR (f->>'max' IS NOT NULL AND (p.metrics->>(f->>'key'))::numeric>(f->>'max')::numeric))
 AND($11::integer IS NULL OR i.created_at<=$3::timestamptz-($11::integer*interval '1 day'))
 AND($12::integer IS NULL OR i.created_at>$3::timestamptz-(($12::integer+1)*interval '1 day'))
 AND(($4='' AND $5='') OR EXISTS(
  SELECT 1 FROM configuration.reporting_memberships m JOIN configuration.reporting_nodes n ON n.id=m.node_id AND n.tenant_id=m.tenant_id AND n.country=m.country
  WHERE m.tenant_id=$1 AND m.country=$2 AND m.identity_id::text=p.identity_id AND m.valid_from<=$3 AND(m.valid_until IS NULL OR m.valid_until>$3)
  AND(NOT $13::boolean OR m.is_primary) AND($4='' OR n.geography_id IN(SELECT id FROM geography)) AND($5='' OR n.id IN(SELECT id FROM reporting))
 )) ORDER BY p.identity_id LIMIT 50001`

func evaluate(ctx context.Context, tx pgx.Tx, tenant, country string, rule Rule, asOf time.Time) ([]string, error) {
	result := []string{}
	attributes := rule.Attributes
	if attributes == nil {
		attributes = map[string]string{}
	}
	attrs, _ := json.Marshal(attributes)
	metrics, _ := json.Marshal(append([]Metric{}, rule.Metrics...))
	rows, err := tx.Query(ctx, evaluateSQL, tenant, country, asOf, rule.GeographyID, rule.ReportingNodeID, append([]string{}, rule.Roles...), rule.PrimaryRoleOnly, append([]string{}, rule.Statuses...), attrs, metrics, rule.MinTenureDays, rule.MaxTenureDays, rule.PrimaryOrganizationOnly)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	for rows.Next() {
		var subject string
		if err = rows.Scan(&subject); err != nil {
			return result, err
		}
		result = append(result, subject)
	}
	if err = rows.Err(); err != nil {
		return result, err
	}
	if len(result) > 50000 {
		return nil, ErrUnavailable
	}
	return result, nil
}
