package franchise

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/financial"
)

type retainedLease struct{ ID, Tenant, Country, Source, Token string }

// ProcessRetainedReturns leases separately from processing. No transaction is
// kept open across an independent dependency or another checkout owner's pool.
func (s *Service) ProcessRetainedReturns(ctx context.Context, limit int) (int, error) {
	if !s.retainedReturns.Load() {
		return 0, ErrIncomplete
	}
	if limit < 1 || limit > 100 {
		return 0, ErrInvalid
	}
	done := 0
	for done < limit {
		lease, ok, err := s.claimRetained(ctx)
		if err != nil || !ok {
			return done, err
		}
		if err = s.applyRetained(ctx, lease); err != nil {
			return done, err
		}
		done++
	}
	return done, nil
}

func (s *Service) claimRetained(ctx context.Context) (retainedLease, bool, error) {
	v := retainedLease{}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return v, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	now := s.clock().UTC()
	var dbNow time.Time
	if err = tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&dbNow); err != nil {
		return v, false, err
	}
	if dbNow.After(now) {
		now = dbNow
	}
	err = tx.QueryRow(ctx, `SELECT authority_id::text,tenant_id::text,country,order_id::text FROM fulfillment.franchise_retained_jobs WHERE state='PENDING' AND next_attempt_at<=$1 AND (lease_until IS NULL OR lease_until<=$1) ORDER BY next_attempt_at,created_at,authority_id FOR UPDATE SKIP LOCKED LIMIT 1`, now).Scan(&v.ID, &v.Tenant, &v.Country, &v.Source)
	if errors.Is(err, pgx.ErrNoRows) {
		return v, false, nil
	}
	if err != nil {
		return v, false, err
	}
	v.Token = uuid.NewString()
	_, err = tx.Exec(ctx, `UPDATE fulfillment.franchise_retained_jobs SET lease_token=$2,lease_until=$3,attempts=attempts+1 WHERE authority_id=$1`, v.ID, v.Token, now.Add(time.Minute))
	if err != nil {
		return v, false, err
	}
	err = tx.Commit(ctx)
	return v, err == nil, err
}

func retainedCostSnapshot(p retainedProof, authorityID string) json.RawMessage {
	b, _ := json.Marshal(struct {
		Version     string          `json:"recognition_version"`
		Kind        string          `json:"source_kind"`
		ID          string          `json:"source_id"`
		AuthorityID string          `json:"authority_id"`
		Fingerprint string          `json:"return_fingerprint"`
		Revenue     int64           `json:"revenue_minor"`
		Original    json.RawMessage `json:"original_authority"`
	}{retainedVersion, SourceCatalog, p.SourceID, authorityID, retainedDigest(p), p.OriginalRevenue - p.ReturnedMinor, p.OriginalAuthority})
	return b
}

func (s *Service) applyRetained(ctx context.Context, v retainedLease) error {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err = retainedScopeLock(ctx, tx, v.Tenant, v.Country); err != nil {
		return err
	}
	var state, token string
	err = tx.QueryRow(ctx, `SELECT state,COALESCE(lease_token::text,'') FROM fulfillment.franchise_retained_jobs WHERE authority_id=$1 AND tenant_id=$2 AND country=$3 AND order_id=$4 FOR UPDATE`, v.ID, v.Tenant, v.Country, v.Source).Scan(&state, &token)
	if err != nil {
		return err
	}
	if state == "APPLIED" || state == "SUPERSEDED" || state == "REQUIRES_REVIEW" {
		return nil
	}
	if token != v.Token {
		return ErrConflict
	}
	var active bool
	var currentID string
	err = tx.QueryRow(ctx, `SELECT authority_id::text,active FROM fulfillment.franchise_retained_cost_heads WHERE tenant_id=$1 AND country=$2 AND order_id=$3`, v.Tenant, v.Country, v.Source).Scan(&currentID, &active)
	if err != nil {
		return err
	}
	finishReview := func(code string) error {
		_, e := tx.Exec(ctx, `UPDATE fulfillment.franchise_retained_jobs SET state='REQUIRES_REVIEW',lease_token=NULL,lease_until=NULL,last_error=$2 WHERE authority_id=$1`, v.ID, code)
		if e != nil {
			return e
		}
		return tx.Commit(ctx)
	}
	if !active || currentID != v.ID {
		_, err = tx.Exec(ctx, `UPDATE fulfillment.franchise_retained_jobs SET state='SUPERSEDED',lease_token=NULL,lease_until=NULL,last_error='AUTHORITY_SUPERSEDED' WHERE authority_id=$1`, v.ID)
		if err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	p, revision, _, err := readRetainedProof(ctx, tx, v.Tenant, v.Country, v.Source)
	if errors.Is(err, ErrIncomplete) {
		return finishReview("SOURCE_EVIDENCE_CHANGED")
	}
	if err != nil {
		return err
	}
	var expectedRevision int64
	var fingerprint, evidence, change string
	var raw []byte
	err = tx.QueryRow(ctx, `SELECT expected_cost_revision,return_fingerprint,costs,evidence_reference,change_id FROM fulfillment.franchise_retained_cost_authorities WHERE id=$1 AND tenant_id=$2 AND country=$3 AND order_id=$4`, v.ID, v.Tenant, v.Country, v.Source).Scan(&expectedRevision, &fingerprint, &raw, &evidence, &change)
	if err != nil {
		return err
	}
	if expectedRevision != revision || retainedDigest(p) != fingerprint {
		return finishReview("APPROVED_SOURCE_CHANGED")
	}
	var costs Costs
	if json.Unmarshal(raw, &costs) != nil {
		return ErrIncomplete
	}
	if _, err = financial.NetProfit(costs.Input(p.OriginalRevenue - p.ReturnedMinor)); err != nil {
		return ErrInvalid
	}
	now := s.clock().UTC()
	var dbNow time.Time
	if err = tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&dbNow); err != nil {
		return err
	}
	if dbNow.After(now) {
		now = dbNow
	}
	_, err = tx.Exec(ctx, `INSERT INTO fulfillment.franchise_cost_history(tenant_id,country,source_kind,order_id,revision,micro_center_id,costs,evidence_reference,revenue_minor,currency,recognized_at,source_snapshot,superseded_at,change_id)
 SELECT tenant_id,country,source_kind,order_id,revision,micro_center_id,costs,evidence_reference,revenue_minor,currency,recognized_at,source_snapshot,$5,$6 FROM fulfillment.franchise_costs WHERE tenant_id=$1 AND country=$2 AND source_kind='CATALOG' AND order_id=$3 AND revision=$4`, v.Tenant, v.Country, v.Source, revision, now, change)
	if err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `SELECT set_config('p4u.franchise_source_kind','CATALOG',true)`); err != nil {
		return err
	}
	r, err := tx.Exec(ctx, `UPDATE fulfillment.franchise_costs SET costs=$5,evidence_reference=$6,revenue_minor=$7,currency=$8,recognized_at=$9,source_snapshot=$10,revision=revision+1,updated_at=$11 WHERE tenant_id=$1 AND country=$2 AND source_kind='CATALOG' AND order_id=$3 AND revision=$4`, v.Tenant, v.Country, v.Source, revision, raw, evidence, p.OriginalRevenue-p.ReturnedMinor, p.Currency, p.CompletedAt, retainedCostSnapshot(p, v.ID), now)
	if err != nil {
		return err
	}
	if r.RowsAffected() != 1 {
		return ErrConflict
	}
	// Mark the cost application in the same transaction so batch rebuilding can
	// validate it. APPLIED with no replacement means costs are ready but another
	// source still needs review; it does not claim earnings were distributed.
	_, err = tx.Exec(ctx, `UPDATE fulfillment.franchise_retained_jobs SET state='APPLIED',applied_cost_revision=$2,applied_at=$3,lease_token=NULL,lease_until=NULL,last_error=NULL WHERE authority_id=$1`, v.ID, revision+1, now)
	if err != nil {
		return err
	}
	previous, replacement, ready, err := s.rebuildRetainedBatch(ctx, tx, v, now)
	if err != nil {
		return err
	}
	code := ""
	if previous != "" && !ready {
		code = "COSTS_APPLIED_BATCH_REQUIRES_REVIEW"
	}
	_, err = tx.Exec(ctx, `UPDATE fulfillment.franchise_retained_jobs SET previous_batch_id=NULLIF($2,'')::uuid,replacement_batch_id=NULLIF($3,'')::uuid,last_error=NULLIF($4,'') WHERE authority_id=$1`, v.ID, previous, replacement, code)
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func retainedApprovedFact(ctx context.Context, q retainedQuerier, tenant, country, id string) (revenueFact, Costs, string, error) {
	f := revenueFact{Reference: SourceReference{SourceKind: SourceCatalog, SourceID: id}}
	p, revision, micro, err := readRetainedProof(ctx, q, tenant, country, id)
	if err != nil {
		return f, Costs{}, "", err
	}
	var authorityID, fp, approvedMicro string
	var approved, saved, current []byte
	var applied int64
	var revenue int64
	var cur string
	var recognized time.Time
	err = q.QueryRow(ctx, `SELECT a.id::text,a.return_fingerprint,a.costs,j.applied_cost_revision,c.costs,c.source_snapshot,c.revenue_minor,c.currency,c.recognized_at,a.micro_center_id::text FROM fulfillment.franchise_retained_cost_heads h JOIN fulfillment.franchise_retained_cost_authorities a ON a.id=h.authority_id AND a.tenant_id=h.tenant_id AND a.country=h.country AND a.order_id=h.order_id JOIN fulfillment.franchise_retained_jobs j ON j.authority_id=a.id AND j.state='APPLIED' JOIN fulfillment.franchise_costs c ON c.tenant_id=h.tenant_id AND c.country=h.country AND c.source_kind='CATALOG' AND c.order_id=h.order_id WHERE h.tenant_id=$1 AND h.country=$2 AND h.order_id=$3 AND h.active`, tenant, country, id).Scan(&authorityID, &fp, &approved, &applied, &current, &saved, &revenue, &cur, &recognized, &approvedMicro)
	if errors.Is(err, pgx.ErrNoRows) {
		return f, Costs{}, "", ErrIncomplete
	}
	if err != nil {
		return f, Costs{}, "", err
	}
	var costs Costs
	if micro != approvedMicro || revision != applied || fp != retainedDigest(p) || !sameAuthority(approved, current) || !sameAuthority(saved, retainedCostSnapshot(p, authorityID)) || revenue != p.OriginalRevenue-p.ReturnedMinor || cur != p.Currency || !recognized.Equal(p.CompletedAt) || json.Unmarshal(current, &costs) != nil {
		return f, Costs{}, "", ErrIncomplete
	}
	f.RevenueMinor, f.Currency, f.PostalCode, f.CompletedAt, f.Authority = revenue, p.Currency, "", p.CompletedAt, saved
	return f, costs, micro, nil
}
