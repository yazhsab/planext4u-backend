package franchise

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/financial"
)

type retainedClaim struct {
	Ref                     SourceReference
	Micro                   *string
	Revenue                 *int64
	Currency                *string
	Recognized              *time.Time
	Costs, Saved, Authority []byte
	Earned                  *int64
	SourceCurrency          *string
	Completed               *time.Time
	Eligible                bool
}

// rebuildRetainedStatement keeps the exact original recipient set and policy.
// It recomputes absolute current source nets, never prorates a prior margin.
func rebuildRetainedStatement(ctx context.Context, q retainedQuerier, tenant, country string, old Statement) (Statement, error) {
	if old.SourceCount < 1 || old.SourceCount > 1000 || len(old.Pools) > 3000 {
		return Statement{}, ErrIncomplete
	}
	query, err := franchiseRevenueSourcesSQL(ctx, q)
	if err != nil {
		return Statement{}, err
	}
	var claims []retainedClaim
	rows, err := q.Query(ctx, query+`SELECT c.source_kind,c.order_id::text,k.micro_center_id::text,k.revenue_minor,k.currency,k.recognized_at,k.costs,k.source_snapshot,s.revenue_minor,s.currency,s.completed_at,s.authority,COALESCE(s.eligible,false)
 FROM fulfillment.franchise_source_claims c LEFT JOIN fulfillment.franchise_costs k ON k.tenant_id=c.tenant_id AND k.country=c.country AND k.source_kind=c.source_kind AND k.order_id=c.order_id
 LEFT JOIN sources s ON s.tenant_id=c.tenant_id AND s.country=c.country AND s.source_kind=c.source_kind AND s.id=c.order_id
 WHERE c.tenant_id=$1 AND c.country=$2 AND c.batch_id=$3 ORDER BY c.source_kind,c.order_id LIMIT 1001`, tenant, country, old.ID)
	if err != nil {
		return Statement{}, err
	}
	for rows.Next() {
		var v retainedClaim
		if err = rows.Scan(&v.Ref.SourceKind, &v.Ref.SourceID, &v.Micro, &v.Revenue, &v.Currency, &v.Recognized, &v.Costs, &v.Saved, &v.Earned, &v.SourceCurrency, &v.Completed, &v.Authority, &v.Eligible); err != nil {
			rows.Close()
			return Statement{}, err
		}
		claims = append(claims, v)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return Statement{}, err
	}
	if len(claims) == 0 || len(claims) > 1000 || old.SourceCount != len(claims) || len(old.SourceReferences) != len(claims) {
		return Statement{}, ErrIncomplete
	}
	for i, c := range claims {
		if c.Ref != old.SourceReferences[i] {
			return Statement{}, ErrIncomplete
		}
	}
	var unclaimed bool
	err = q.QueryRow(ctx, query+`SELECT EXISTS(SELECT 1 FROM sources s WHERE ((s.completed_at>=$3 AND s.completed_at<$4) OR s.completed_at IS NULL) AND NOT EXISTS(SELECT 1 FROM fulfillment.franchise_source_claims c WHERE c.tenant_id=$1 AND c.country=$2 AND c.batch_id=$5 AND c.source_kind=s.source_kind AND c.order_id=s.id))
 OR EXISTS(SELECT 1 FROM ordering.retained_catalog_sources s WHERE s.tenant_id=$1 AND s.country=$2 AND s.completed_at>=$3 AND s.completed_at<$4 AND NOT EXISTS(SELECT 1 FROM fulfillment.franchise_source_claims c WHERE c.tenant_id=$1 AND c.country=$2 AND c.batch_id=$5 AND c.source_kind='CATALOG' AND c.order_id=s.id))`, tenant, country, old.Period.StartsAt, old.Period.EndsAt, old.ID).Scan(&unclaimed)
	if err != nil {
		return Statement{}, err
	}
	if unclaimed {
		return Statement{}, ErrIncomplete
	}
	type node struct{ Tier, Parent string }
	network := map[string]node{}
	centerIDs := []string{}
	for _, pool := range old.Pools {
		if !validID(pool.CenterID) {
			return Statement{}, ErrIncomplete
		}
		centerIDs = append(centerIDs, pool.CenterID)
	}
	rows, err = q.Query(ctx, `SELECT id::text,tier,COALESCE(parent_id::text,'') FROM fulfillment.franchise_centers WHERE tenant_id=$1 AND country=$2 AND id=ANY($3::uuid[])`, tenant, country, centerIDs)
	if err != nil {
		return Statement{}, err
	}
	for rows.Next() {
		var id string
		var n node
		if err = rows.Scan(&id, &n.Tier, &n.Parent); err != nil {
			rows.Close()
			return Statement{}, err
		}
		network[id] = n
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return Statement{}, err
	}
	nets := map[string]int64{}
	net := int64(0)
	for _, c := range claims {
		var costs Costs
		var earned int64
		var micro string
		var completed time.Time
		var marker struct {
			Version string `json:"recognition_version"`
		}
		_ = json.Unmarshal(c.Saved, &marker)
		if marker.Version == retainedVersion {
			if c.Ref.SourceKind != SourceCatalog {
				return Statement{}, ErrIncomplete
			}
			f, verified, m, e := retainedApprovedFact(ctx, q, tenant, country, c.Ref.SourceID)
			if e != nil {
				return Statement{}, e
			}
			costs, earned, micro, completed = verified, f.RevenueMinor, m, f.CompletedAt
		} else {
			if !c.Eligible || c.Micro == nil || c.Revenue == nil || c.Currency == nil || c.Recognized == nil || c.Earned == nil || c.SourceCurrency == nil || c.Completed == nil || *c.Revenue != *c.Earned || *c.Currency != old.Currency || *c.SourceCurrency != old.Currency || !c.Recognized.Equal(*c.Completed) || json.Unmarshal(c.Costs, &costs) != nil || len(c.Saved) > 0 && !sameAuthority(c.Saved, c.Authority) {
				return Statement{}, ErrIncomplete
			}
			earned, micro, completed = *c.Revenue, *c.Micro, *c.Completed
		}
		if completed.Before(old.Period.StartsAt) || !completed.Before(old.Period.EndsAt) {
			return Statement{}, ErrIncomplete
		}
		n, e := financial.NetProfit(costs.Input(earned))
		if e != nil {
			return Statement{}, ErrInvalid
		}
		net, e = signedAdd(net, n)
		if e != nil {
			return Statement{}, e
		}
		current := micro
		for _, tier := range []string{"MICRO", "MINI", "MASTER"} {
			node, ok := network[current]
			if !ok || node.Tier != tier {
				return Statement{}, ErrIncomplete
			}
			nets[current], e = signedAdd(nets[current], n)
			if e != nil {
				return Statement{}, e
			}
			current = node.Parent
		}
	}
	if len(nets) != len(old.Pools) {
		return Statement{}, ErrIncomplete
	}
	result := old
	result.NetProfitMinor = net
	result.PlatformRetainedMinor = net
	result.Pools = []CenterPool{}
	seen := map[string]bool{}
	for _, p := range old.Pools {
		n, ok := nets[p.CenterID]
		if !ok || seen[p.CenterID] {
			return Statement{}, ErrIncomplete
		}
		seen[p.CenterID] = true
		if node, ok := network[p.CenterID]; !ok || node.Tier != p.Pool.Tier {
			return Statement{}, ErrIncomplete
		}
		holders := []string{}
		for _, share := range p.Pool.Shares {
			if !validID(share.HolderID) {
				return Statement{}, ErrIncomplete
			}
			holders = append(holders, share.HolderID)
		}
		d, e := financial.Distribute(n, map[string][]string{p.Pool.Tier: holders})
		if e != nil {
			return Statement{}, e
		}
		for _, pool := range d.Pools {
			if pool.Tier == p.Pool.Tier {
				if pool.RateBasisPoints != p.Pool.RateBasisPoints {
					return Statement{}, ErrIncomplete
				}
				result.Pools = append(result.Pools, CenterPool{p.CenterID, n, pool})
				result.PlatformRetainedMinor, e = signedAdd(result.PlatformRetainedMinor, -pool.AmountMinor)
				if e != nil {
					return Statement{}, e
				}
			}
		}
	}
	sort.Slice(result.Pools, func(i, j int) bool { return result.Pools[i].CenterID < result.Pools[j].CenterID })
	return result, nil
}

func (s *Service) rebuildRetainedBatch(ctx context.Context, tx pgx.Tx, v retainedLease, now time.Time) (string, string, bool, error) {
	var previous string
	var raw []byte
	err := tx.QueryRow(ctx, `SELECT b.id::text,b.snapshot FROM fulfillment.franchise_source_claims c JOIN fulfillment.franchise_batches b ON b.tenant_id=c.tenant_id AND b.country=c.country AND b.id=c.batch_id AND b.state='POSTED' WHERE c.tenant_id=$1 AND c.country=$2 AND c.source_kind='CATALOG' AND c.order_id=$3`, v.Tenant, v.Country, v.Source).Scan(&previous, &raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", true, nil
	}
	if err != nil {
		return "", "", false, err
	}
	var old Statement
	if json.Unmarshal(raw, &old) != nil || old.ID != previous || old.State != "POSTED" || old.Period.PolicyVersion != financial.Version {
		return previous, "", false, ErrIncomplete
	}
	st, err := rebuildRetainedStatement(ctx, tx, v.Tenant, v.Country, old)
	if errors.Is(err, ErrIncomplete) || errors.Is(err, ErrInvalid) {
		return previous, "", false, nil
	}
	if err != nil {
		return previous, "", false, err
	}
	st.ID = uuid.NewString()
	st.State = "POSTED"
	st.RequiresReconciliation = false
	encoded := encodeRetainedStatement(st, previous)
	if _, err = tx.Exec(ctx, `UPDATE fulfillment.franchise_batches SET state='REVERSED',reversed_at=$4 WHERE tenant_id=$1 AND country=$2 AND id=$3 AND state='POSTED'`, v.Tenant, v.Country, previous, now); err != nil {
		return previous, "", false, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO fulfillment.franchise_profit_entries(id,tenant_id,country,batch_id,center_id,holder_id,amount_minor,currency,kind,reverses_id,created_at) SELECT gen_random_uuid(),tenant_id,country,batch_id,center_id,holder_id,-amount_minor,currency,'REVERSAL',id,$4 FROM fulfillment.franchise_profit_entries WHERE tenant_id=$1 AND country=$2 AND batch_id=$3 AND kind='ACCRUAL'`, v.Tenant, v.Country, previous, now); err != nil {
		return previous, "", false, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO fulfillment.franchise_batches(id,tenant_id,country,starts_at,ends_at,policy_version,currency,state,snapshot,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,'POSTED',$8,$9)`, st.ID, v.Tenant, v.Country, st.Period.StartsAt, st.Period.EndsAt, st.Period.PolicyVersion, st.Currency, encoded, now); err != nil {
		return previous, "", false, err
	}
	// The old claims are moved atomically. Existing payout reservations and all
	// verified paid cash remain attached to their original immutable entries.
	if _, err = tx.Exec(ctx, `DELETE FROM fulfillment.franchise_source_claims WHERE tenant_id=$1 AND country=$2 AND batch_id=$3`, v.Tenant, v.Country, previous); err != nil {
		return previous, "", false, err
	}
	for _, ref := range st.SourceReferences {
		if _, err = tx.Exec(ctx, `INSERT INTO fulfillment.franchise_source_claims(tenant_id,country,source_kind,order_id,batch_id) VALUES($1,$2,$3,$4,$5)`, v.Tenant, v.Country, ref.SourceKind, ref.SourceID, st.ID); err != nil {
			return previous, "", false, err
		}
	}
	for _, pool := range st.Pools {
		for _, share := range pool.Pool.Shares {
			if _, err = tx.Exec(ctx, `INSERT INTO fulfillment.franchise_profit_entries(id,tenant_id,country,batch_id,center_id,holder_id,amount_minor,currency,kind,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,'ACCRUAL',$9)`, uuid.NewString(), v.Tenant, v.Country, st.ID, pool.CenterID, share.HolderID, share.AmountMinor, st.Currency, now); err != nil {
				return previous, "", false, err
			}
		}
	}
	_, err = tx.Exec(ctx, `INSERT INTO fulfillment.franchise_retained_replacements(previous_batch_id,replacement_batch_id,authority_id,tenant_id,country,order_id,return_fingerprint,created_at) VALUES($1,$2,$3,$4,$5,$6,(SELECT return_fingerprint FROM fulfillment.franchise_retained_cost_authorities WHERE id=$3),$7)`, previous, st.ID, v.ID, v.Tenant, v.Country, v.Source, now)
	return previous, st.ID, true, err
}
