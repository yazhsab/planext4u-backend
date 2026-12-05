package organization

import (
	"context"
	"time"
)

func (s *Service) Workspace(ctx context.Context, tenant, country string) (Workspace, error) {
	w := Workspace{Country: country, Geography: []Geography{}, ReportingNodes: []ReportingNode{}, Members: []Membership{}, RoleDefinitions: RoleDefinitions(), SnapshotAt: s.clock().UTC()}
	if !validScope(tenant, country) {
		return w, ErrForbidden
	}
	rows, err := s.pool.Query(ctx, geographySelect+`WHERE g.tenant_id=$1 AND (g.country=$2 OR g.kind='HQ') ORDER BY g.level,g.code,g.id LIMIT 1001`, tenant, country)
	if err != nil {
		return w, err
	}
	for rows.Next() {
		g, e := scanGeography(rows)
		if e != nil {
			rows.Close()
			return w, e
		}
		w.Geography = append(w.Geography, g)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return w, err
	}
	if len(w.Geography) > 1000 {
		w.HasMore = true
		w.Geography = w.Geography[:1000]
	}
	rows, err = s.pool.Query(ctx, reportingSelect+`WHERE tenant_id=$1 AND country=$2 ORDER BY level,name,id LIMIT 1001`, tenant, country)
	if err != nil {
		return w, err
	}
	for rows.Next() {
		n, e := scanReporting(rows)
		if e != nil {
			rows.Close()
			return w, e
		}
		w.ReportingNodes = append(w.ReportingNodes, n)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return w, err
	}
	if len(w.ReportingNodes) > 1000 {
		w.HasMore = true
		w.ReportingNodes = w.ReportingNodes[:1000]
	}
	rows, err = s.pool.Query(ctx, membershipSelect+`WHERE m.tenant_id=$1 AND m.country=$2 ORDER BY m.updated_at DESC,m.id LIMIT 501`, tenant, country, w.SnapshotAt)
	if err != nil {
		return w, err
	}
	for rows.Next() {
		m, e := scanMembership(rows)
		if e != nil {
			rows.Close()
			return w, e
		}
		w.Members = append(w.Members, m)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return w, err
	}
	if len(w.Members) > 500 {
		w.HasMore = true
		w.Members = w.Members[:500]
	}
	return w, nil
}

// GeographyPath returns the current root-to-node path. A country-scoped caller
// can see the shared tenant HQ but never another country's subtree.
func (s *Service) GeographyPath(ctx context.Context, tenant, country, id string) ([]Geography, error) {
	result := []Geography{}
	if !validScope(tenant, country) || !validID(id) {
		return result, ErrInvalid
	}
	rows, err := s.pool.Query(ctx, `WITH RECURSIVE path AS(
 SELECT id,parent_id,level FROM configuration.geography_nodes WHERE tenant_id=$1 AND (country=$2 OR kind='HQ') AND id=$3
 UNION ALL SELECT p.id,p.parent_id,p.level FROM configuration.geography_nodes p JOIN path c ON p.id=c.parent_id AND p.level=c.level-1
 WHERE p.tenant_id=$1 AND (p.country=$2 OR p.kind='HQ') AND c.level>1)
 `+geographySelect+`WHERE g.tenant_id=$1 AND g.id IN(SELECT id FROM path) ORDER BY g.level`, tenant, country, id)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	for rows.Next() {
		g, e := scanGeography(rows)
		if e != nil {
			return result, e
		}
		result = append(result, g)
	}
	if err = rows.Err(); err != nil {
		return result, err
	}
	if len(result) == 0 {
		return result, ErrNotFound
	}
	if result[0].Level != 1 || len(result) != result[len(result)-1].Level {
		return result, ErrIncomplete
	}
	return result, nil
}

func (s *Service) ReportingPath(ctx context.Context, tenant, country, id string) ([]ReportingNode, error) {
	result := []ReportingNode{}
	if !validScope(tenant, country) || !validID(id) {
		return result, ErrInvalid
	}
	rows, err := s.pool.Query(ctx, `WITH RECURSIVE path AS(
 SELECT id,parent_id,level FROM configuration.reporting_nodes WHERE tenant_id=$1 AND country=$2 AND id=$3
 UNION ALL SELECT p.id,p.parent_id,p.level FROM configuration.reporting_nodes p JOIN path c ON p.id=c.parent_id AND p.level=c.level-1
 WHERE p.tenant_id=$1 AND p.country=$2 AND c.level>1)
 `+reportingSelect+`WHERE tenant_id=$1 AND country=$2 AND id IN(SELECT id FROM path) ORDER BY level`, tenant, country, id)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	for rows.Next() {
		n, e := scanReporting(rows)
		if e != nil {
			return result, e
		}
		result = append(result, n)
	}
	if err = rows.Err(); err != nil {
		return result, err
	}
	if len(result) == 0 {
		return result, ErrNotFound
	}
	if result[0].Level != 1 || len(result) != result[len(result)-1].Level {
		return result, ErrIncomplete
	}
	return result, nil
}

// ContainsGeography includes the ancestor itself, which is useful for tier and
// audience criteria scoped to an exact city or state.
func (s *Service) ContainsGeography(ctx context.Context, tenant, country, ancestor, id string) (bool, error) {
	if !validID(ancestor) {
		return false, ErrInvalid
	}
	path, err := s.GeographyPath(ctx, tenant, country, id)
	if err != nil {
		return false, err
	}
	for _, node := range path {
		if node.ID == ancestor {
			return true, nil
		}
	}
	return false, nil
}
func (s *Service) ContainsReporting(ctx context.Context, tenant, country, ancestor, id string) (bool, error) {
	if !validID(ancestor) {
		return false, ErrInvalid
	}
	path, err := s.ReportingPath(ctx, tenant, country, id)
	if err != nil {
		return false, err
	}
	for _, node := range path {
		if node.ID == ancestor {
			return true, nil
		}
	}
	return false, nil
}

func (s *Service) GeographyForPostalCode(ctx context.Context, tenant, country, postal string) (Geography, error) {
	if !validScope(tenant, country) {
		return Geography{}, ErrForbidden
	}
	codes, ok := postalCodes([]string{postal})
	if !ok {
		return Geography{}, ErrInvalid
	}
	return scanGeography(s.pool.QueryRow(ctx, geographySelect+`WHERE g.tenant_id=$1 AND g.country=$2 AND g.id=(SELECT node_id FROM configuration.geography_postal_codes WHERE tenant_id=$1 AND country=$2 AND postal_code=$3)`, tenant, country, codes[0]))
}

// MembersInReportingSubtree pages effective memberships against the current
// canonical reporting tree and currently active identity authority. It returns
// role data, not administrative grants.
// Historical tree changes remain in the audit history; this is not an as-of
// reconstruction of old parent relationships.
func (s *Service) MembersInReportingSubtree(ctx context.Context, tenant, country, nodeID string, asOf time.Time, cursor string, limit int) (MemberPage, error) {
	page := MemberPage{Items: []Membership{}}
	if !validScope(tenant, country) || !validID(nodeID) || cursor != "" && !validID(cursor) {
		return page, ErrInvalid
	}
	if limit == 0 {
		limit = 100
	}
	if limit < 1 || limit > 1000 {
		return page, ErrInvalid
	}
	if asOf.IsZero() {
		asOf = s.clock().UTC()
	}
	if _, err := getReporting(ctx, s.pool, tenant, country, nodeID); err != nil {
		return page, err
	}
	rows, err := s.pool.Query(ctx, `WITH RECURSIVE subtree AS(
 SELECT id,level FROM configuration.reporting_nodes WHERE tenant_id=$1 AND country=$2 AND id=$4
 UNION ALL SELECT n.id,n.level FROM configuration.reporting_nodes n JOIN subtree p ON n.parent_id=p.id AND n.level=p.level+1
 WHERE n.tenant_id=$1 AND n.country=$2 AND p.level<12)
 `+membershipSelect+`WHERE m.tenant_id=$1 AND m.country=$2 AND m.node_id IN(SELECT id FROM subtree)
 AND m.valid_from<=$3 AND (m.valid_until IS NULL OR m.valid_until>$3) AND i.id IS NOT NULL AND i.created_at<=$3 AND i.disabled_at IS NULL
 AND ($5='' OR m.id>NULLIF($5,'')::uuid) ORDER BY m.id LIMIT $6`, tenant, country, asOf.UTC(), nodeID, cursor, limit+1)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	for rows.Next() {
		m, e := scanMembership(rows)
		if e != nil {
			return page, e
		}
		page.Items = append(page.Items, m)
	}
	if err = rows.Err(); err != nil {
		return page, err
	}
	if len(page.Items) > limit {
		page.Items = page.Items[:limit]
		page.NextCursor = page.Items[len(page.Items)-1].ID
	}
	return page, nil
}
