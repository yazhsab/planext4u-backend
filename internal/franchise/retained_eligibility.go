package franchise

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"
)

func retainedBatchEligibility(ctx context.Context, q retainedQuerier, tenant, country, id string) (bool, error) {
	var raw []byte
	var state string
	err := q.QueryRow(ctx, `SELECT snapshot,state FROM fulfillment.franchise_batches WHERE tenant_id=$1 AND country=$2 AND id=$3 AND snapshot->>'return_adjustment_version'=$4`, tenant, country, id, retainedVersion).Scan(&raw, &state)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if state != "POSTED" {
		return false, nil
	}
	var stored retainedStatement
	if json.Unmarshal(raw, &stored) != nil || stored.ID != id || stored.State != "POSTED" {
		return false, nil
	}
	st := stored.Statement
	if stored.ReplacesBatchID != "" {
		var lineage bool
		err = q.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM fulfillment.franchise_retained_replacements r JOIN fulfillment.franchise_batches p ON p.id=r.previous_batch_id AND p.tenant_id=r.tenant_id AND p.country=r.country AND p.state='REVERSED' WHERE r.tenant_id=$1 AND r.country=$2 AND r.previous_batch_id=$3 AND r.replacement_batch_id=$4)`, tenant, country, stored.ReplacesBatchID, id).Scan(&lineage)
		if err != nil {
			return false, err
		}
		if !lineage {
			return false, nil
		}
	}
	current, err := rebuildRetainedStatement(ctx, q, tenant, country, st)
	if errors.Is(err, ErrIncomplete) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if current.NetProfitMinor != st.NetProfitMinor || current.PlatformRetainedMinor != st.PlatformRetainedMinor || !sameAuthority(mustJSON(current.Pools), mustJSON(st.Pools)) {
		return false, nil
	}
	type key struct{ Center, Holder string }
	expected := map[key]int64{}
	for _, pool := range st.Pools {
		for _, share := range pool.Pool.Shares {
			k := key{pool.CenterID, share.HolderID}
			if _, duplicate := expected[k]; duplicate {
				return false, nil
			}
			expected[k] = share.AmountMinor
		}
	}
	rows, err := q.Query(ctx, `SELECT center_id::text,holder_id::text,amount_minor,currency,kind FROM fulfillment.franchise_profit_entries WHERE tenant_id=$1 AND country=$2 AND batch_id=$3 ORDER BY id`, tenant, country, id)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var center, holder, currency, kind string
		var amount int64
		if err = rows.Scan(&center, &holder, &amount, &currency, &kind); err != nil {
			return false, err
		}
		k := key{center, holder}
		want, ok := expected[k]
		if !ok || kind != "ACCRUAL" || currency != st.Currency || want != amount {
			return false, nil
		}
		delete(expected, k)
		count++
	}
	if err = rows.Err(); err != nil {
		return false, err
	}
	return len(expected) == 0 && (count > 0 || len(st.Pools) > 0), nil
}

func mustJSON(v any) []byte { b, _ := json.Marshal(v); return b }

// Only the durable internal snapshot has replacement metadata. The public
// statement projection remains unchanged and does not leak internal lineage.
type retainedStatement struct {
	Statement
	ReturnAdjustmentVersion string `json:"return_adjustment_version"`
	ReplacesBatchID         string `json:"replaces_batch_id,omitempty"`
}

func encodeRetainedStatement(st Statement, previous string) []byte {
	return mustJSON(retainedStatement{Statement: st, ReturnAdjustmentVersion: retainedVersion, ReplacesBatchID: previous})
}
