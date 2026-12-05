package franchise

import (
	"context"
	"encoding/json"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/financial"
	"sort"
	"time"
)

type periodFacts struct {
	IDs         []string
	Sources     []SourceReference
	Net         int64
	Nets        map[string]int64
	Tiers       map[string]string
	Holders     map[string][]string
	HasRetained bool
}

// A period is loaded in a fixed number of scoped queries. It must include every
// completed order, with an exact cost record and a currently settled receipt.
// Missing or refunded receipts fail the whole close rather than dropping orders.
func loadPeriod(ctx context.Context, tx pgx.Tx, a Authorization, p Period, currency string) (periodFacts, error) {
	f := periodFacts{IDs: []string{}, Sources: []SourceReference{}, Nets: map[string]int64{}, Tiers: map[string]string{}, Holders: map[string][]string{}}
	query, err := franchiseRevenueSourcesSQL(ctx, tx)
	if err != nil {
		return f, err
	}
	rows, err := tx.Query(ctx, query+`SELECT s.source_kind,s.id::text,s.completed_at,s.revenue_minor,s.currency,s.authority,s.eligible,
 c.micro_center_id::text,c.revenue_minor,c.currency,c.costs,c.recognized_at,c.source_snapshot
 FROM sources s
 LEFT JOIN fulfillment.franchise_costs c ON c.tenant_id=s.tenant_id AND c.country=s.country AND c.source_kind=s.source_kind AND c.order_id=s.id
 WHERE s.tenant_id=$1 AND s.country=$2 AND ((s.completed_at >= $3 AND s.completed_at < $4) OR s.completed_at IS NULL)
 ORDER BY s.source_kind,s.id LIMIT 100001`, a.TenantID, a.Country, p.StartsAt, p.EndsAt)
	if err != nil {
		return f, err
	}
	microNets := map[string]int64{}
	var collected []retainedClaim
	for rows.Next() {
		var ref SourceReference
		var completed *time.Time
		var earned int64
		var sourceCurrency string
		var authority, raw, saved []byte
		var eligible bool
		var micro, costCurrency *string
		var revenue *int64
		var recognized *time.Time
		if err = rows.Scan(&ref.SourceKind, &ref.SourceID, &completed, &earned, &sourceCurrency, &authority, &eligible, &micro, &revenue, &costCurrency, &raw, &recognized, &saved); err != nil {
			rows.Close()
			return f, err
		}
		collected = append(collected, retainedClaim{Ref: ref, Micro: micro, Revenue: revenue, Currency: costCurrency, Recognized: recognized, Costs: raw, Saved: saved, Authority: authority, Earned: &earned, SourceCurrency: &sourceCurrency, Completed: completed, Eligible: eligible})
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return f, err
	}
	var retainedReader bool
	if err = tx.QueryRow(ctx, `SELECT to_regclass('ordering.retained_catalog_sources') IS NOT NULL`).Scan(&retainedReader); err != nil {
		return f, err
	}
	if retainedReader {
		catalogIDs := []string{}
		for _, row := range collected {
			if row.Ref.SourceKind == SourceCatalog {
				catalogIDs = append(catalogIDs, row.Ref.SourceID)
			}
		}
		rows, err = tx.Query(ctx, `SELECT o.id::text,o.completed_at,c.micro_center_id::text,c.revenue_minor,c.currency,c.recognized_at,c.costs,c.source_snapshot FROM ordering.retained_catalog_sources o LEFT JOIN fulfillment.franchise_costs c ON c.tenant_id=o.tenant_id AND c.country=o.country AND c.source_kind='CATALOG' AND c.order_id=o.id WHERE o.tenant_id=$1 AND o.country=$2 AND o.completed_at>=$3 AND o.completed_at<$4 AND NOT(o.id=ANY($5::uuid[])) ORDER BY o.id LIMIT 100001`, a.TenantID, a.Country, p.StartsAt, p.EndsAt, catalogIDs)
		if err != nil {
			return f, err
		}
		for rows.Next() {
			v := retainedClaim{Ref: SourceReference{SourceKind: SourceCatalog}}
			zero := int64(0)
			empty := ""
			v.Earned, v.SourceCurrency = &zero, &empty
			if err = rows.Scan(&v.Ref.SourceID, &v.Completed, &v.Micro, &v.Revenue, &v.Currency, &v.Recognized, &v.Costs, &v.Saved); err != nil {
				rows.Close()
				return f, err
			}
			collected = append(collected, v)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return f, err
		}
	}
	sort.Slice(collected, func(i, j int) bool {
		if collected[i].Ref.SourceKind != collected[j].Ref.SourceKind {
			return collected[i].Ref.SourceKind < collected[j].Ref.SourceKind
		}
		return collected[i].Ref.SourceID < collected[j].Ref.SourceID
	})
	// Release the active result before independently checking a returned source
	// on this same transaction/connection (including MaxConns=1 owners).
	for _, row := range collected {
		ref, completed, earned, sourceCurrency, authority, eligible := row.Ref, row.Completed, *row.Earned, *row.SourceCurrency, row.Authority, row.Eligible
		micro, revenue, costCurrency, recognized, raw, saved := row.Micro, row.Revenue, row.Currency, row.Recognized, row.Costs, row.Saved
		var c Costs
		var marker struct {
			Version string `json:"recognition_version"`
		}
		_ = json.Unmarshal(saved, &marker)
		if marker.Version == retainedVersion && ref.SourceKind == SourceCatalog {
			fact, costs, m, e := retainedApprovedFact(ctx, tx, a.TenantID, a.Country, ref.SourceID)
			if e != nil {
				return f, e
			}
			if fact.Currency != currency {
				return f, ErrIncomplete
			}
			c, earned, completed, micro = costs, fact.RevenueMinor, &fact.CompletedAt, &m
			f.HasRetained = true
		} else if !eligible || completed == nil || micro == nil || revenue == nil || costCurrency == nil || recognized == nil || !recognized.Equal(*completed) || sourceCurrency != currency || *costCurrency != currency || earned != *revenue || json.Unmarshal(raw, &c) != nil || len(saved) > 0 && !sameAuthority(saved, authority) {
			return f, ErrIncomplete
		}
		net, e := financial.NetProfit(c.Input(earned))
		if e != nil {
			return f, ErrInvalid
		}
		microNets[*micro], err = signedAdd(microNets[*micro], net)
		if err != nil {
			return f, err
		}
		f.Net, err = signedAdd(f.Net, net)
		if err != nil {
			return f, err
		}
		f.Sources = append(f.Sources, ref)
		if ref.SourceKind == SourceCatalog {
			f.IDs = append(f.IDs, ref.SourceID)
		}
	}

	if len(f.Sources) > 100000 {
		return f, ErrInvalid
	}
	type node struct {
		tier, parent string
		codes        []string
	}
	network := map[string]node{}
	rows, err = tx.Query(ctx, `SELECT id::text,tier,COALESCE(parent_id::text,''),postal_codes FROM fulfillment.franchise_centers WHERE tenant_id=$1 AND country=$2`, a.TenantID, a.Country)
	if err != nil {
		return f, err
	}
	for rows.Next() {
		var id, tier, parent string
		var codes []string
		if err = rows.Scan(&id, &tier, &parent, &codes); err != nil {
			rows.Close()
			return f, err
		}
		network[id] = node{tier, parent, codes}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return f, err
	}
	children := map[string]int{}
	coverage := map[string]map[string]bool{}
	for _, n := range network {
		if n.parent != "" {
			children[n.parent]++
			if coverage[n.parent] == nil {
				coverage[n.parent] = map[string]bool{}
			}
			for _, code := range n.codes {
				coverage[n.parent][code] = true
			}
		}
	}
	for micro, net := range microNets {
		current := micro
		for _, tier := range []string{"MICRO", "MINI", "MASTER"} {
			n, exists := network[current]
			if !exists || n.tier != tier {
				return f, ErrIncomplete
			}
			if tier != "MICRO" {
				expected := 4
				if tier == "MASTER" {
					expected = 10
				}
				if children[current] != expected || len(coverage[current]) != len(n.codes) {
					return f, ErrIncomplete
				}
				for _, code := range n.codes {
					if !coverage[current][code] {
						return f, ErrIncomplete
					}
				}
			}
			f.Nets[current], err = signedAdd(f.Nets[current], net)
			if err != nil {
				return f, err
			}
			f.Tiers[current] = tier
			current = n.parent
		}
	}
	centers := []string{}
	for id := range f.Nets {
		centers = append(centers, id)
	}
	// Closing a historical period uses the last effective participant decision
	// before its exclusive end. A later rejection must not erase earned cash.
	// Unmanaged legacy holders retain the former ONLINE operational default.
	rows, err = tx.Query(ctx, `SELECT l.center_id::text,l.holder_id::text FROM fulfillment.franchise_licenses l WHERE l.tenant_id=$1 AND l.country=$2 AND l.center_id=ANY($3::uuid[]) AND l.valid_from<$4 AND (l.valid_until IS NULL OR l.valid_until >= $4)
 AND COALESCE((SELECT h.status FROM identity.participant_status_history h WHERE h.tenant_id=l.tenant_id::text AND h.country=l.country AND h.identity_id=l.holder_id::text AND h.effective_at<$4 ORDER BY h.effective_at DESC,h.revision DESC LIMIT 1),'ONLINE')='ONLINE'
 ORDER BY l.center_id,l.holder_id`, a.TenantID, a.Country, centers, p.EndsAt)
	if err != nil {
		return f, err
	}
	defer rows.Close()
	for rows.Next() {
		var center, holder string
		if err = rows.Scan(&center, &holder); err != nil {
			return f, err
		}
		f.Holders[center] = append(f.Holders[center], holder)
	}
	return f, rows.Err()
}
