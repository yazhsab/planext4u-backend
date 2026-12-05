package promotions

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"
)

// Published resolves a single exact code. It never treats an unavailable source
// or invalid published proof as a zero discount or a legacy unrestricted offer.
func (s *Service) Published(ctx context.Context, scope Scope, code string) (Authority, error) {
	if ctx == nil || !validScope(scope) || !codePattern.MatchString(code) {
		return Authority{}, ErrInvalid
	}
	tx, e := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if e != nil {
		return Authority{}, e
	}
	defer tx.Rollback(ctx)
	if e = lock(ctx, tx, scope, false); e != nil {
		return Authority{}, e
	}
	v, e := published(ctx, tx, scope, code)
	if e != nil {
		return Authority{}, e
	}
	return v, tx.Commit(ctx)
}
func published(ctx context.Context, tx pgx.Tx, scope Scope, code string) (Authority, error) {
	var v Authority
	var raw []byte
	e := tx.QueryRow(ctx, `SELECT campaign_id::text,revision,draft_revision,terms,fingerprint FROM commerce.promotion_discount_authority WHERE tenant_id=$1 AND country=$2 AND code=$3 AND starts_at<=clock_timestamp() AND ends_at>clock_timestamp()`, scope.TenantID, scope.Country, code).Scan(&v.CampaignID, &v.Revision, &v.DraftRevision, &raw, &v.Fingerprint)
	if errors.Is(e, pgx.ErrNoRows) {
		return v, ErrInactive
	}
	if e != nil {
		return v, e
	}
	if json.Unmarshal(raw, &v.Terms) != nil || !validTerms(scope, v.Terms) || v.Terms.Code != code || v.Fingerprint != fingerprint(scope, v.CampaignID, v.DraftRevision, v.Terms) {
		return Authority{}, ErrConflict
	}
	v.Fingerprint = fingerprint(scope, v.CampaignID, v.Revision, v.Terms)
	return v, nil
}

// ValidateInTransaction belongs in the durable NEW checkout authorization
// transaction before stock or tender effects. Existing authorized intent replay
// retains its original purchased terms without re-running this prospective gate.
func (s *Service) ValidateInTransaction(ctx context.Context, tx pgx.Tx, scope Scope, expected Authority) error {
	if ctx == nil || tx == nil || !validScope(scope) || !validID(expected.CampaignID) || expected.Revision < 1 || expected.DraftRevision < 1 || expected.DraftRevision >= expected.Revision || !validTerms(scope, expected.Terms) || expected.Fingerprint != fingerprint(scope, expected.CampaignID, expected.Revision, expected.Terms) {
		return ErrInvalid
	}
	var isolation string
	if e := tx.QueryRow(ctx, `SHOW transaction_isolation`).Scan(&isolation); e != nil {
		return e
	}
	if isolation != "read committed" {
		return ErrInvalid
	}
	if e := lock(ctx, tx, scope, false); e != nil {
		return e
	}
	actual, e := published(ctx, tx, scope, expected.Terms.Code)
	if e != nil {
		return e
	}
	if actual != expected {
		return ErrConflict
	}
	return nil
}

// List's cursor is an untrusted ID only, never tenant/country authority. Every
// query retains the trusted scope; incomplete source proof fails the whole read.
func (s *Service) List(ctx context.Context, scope Scope, after string, limit int) (Page, error) {
	out := Page{Items: []Campaign{}}
	if ctx == nil || !validScope(scope) || (after != "" && !validID(after)) || limit < 1 || limit > 100 {
		return out, ErrInvalid
	}
	tx, e := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if e != nil {
		return out, e
	}
	defer tx.Rollback(ctx)
	if e = lock(ctx, tx, scope, false); e != nil {
		return out, e
	}
	rows, e := tx.Query(ctx, `SELECT h.id::text,h.revision,h.draft_revision,v.fingerprint,v.terms,h.active_revision,h.publication_revision,p.fingerprint,p.terms,h.updated_at FROM commerce.promotion_campaign_heads h JOIN commerce.promotion_campaign_versions v ON v.campaign_id=h.id AND v.revision=h.draft_revision LEFT JOIN commerce.promotion_campaign_versions p ON p.campaign_id=h.id AND p.revision=h.active_revision WHERE h.tenant_id=$1 AND h.country=$2 AND ($3='' OR h.id>NULLIF($3,'')::uuid) ORDER BY h.id LIMIT $4`, scope.TenantID, scope.Country, after, limit+1)
	if e != nil {
		return out, e
	}
	defer rows.Close()
	for rows.Next() {
		v, err := scanCampaign(rows, scope)
		if err != nil {
			return out, err
		}
		out.Items = append(out.Items, v)
	}
	if e = rows.Err(); e != nil {
		return out, e
	}
	rows.Close()
	if len(out.Items) > limit {
		out.Items = out.Items[:limit]
		out.NextCursor = out.Items[limit-1].ID
	}
	return out, tx.Commit(ctx)
}

func scanCampaign(row pgx.Row, scope Scope) (Campaign, error) {
	var v Campaign
	var raw, published []byte
	var active, publication *int64
	var fp *string
	if err := row.Scan(&v.ID, &v.Revision, &v.DraftRevision, &v.DraftFingerprint, &raw, &active, &publication, &fp, &published, &v.UpdatedAt); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return v, ErrNotFound
		}
		return v, err
	}
	if json.Unmarshal(raw, &v.Draft) != nil || !validTerms(scope, v.Draft) || v.DraftFingerprint != fingerprint(scope, v.ID, v.DraftRevision, v.Draft) {
		return Campaign{}, ErrConflict
	}
	if active != nil {
		var terms Terms
		if fp == nil || publication == nil || *publication <= *active || json.Unmarshal(published, &terms) != nil || !validTerms(scope, terms) || terms.Code != v.Draft.Code || *fp != fingerprint(scope, v.ID, *active, terms) {
			return Campaign{}, ErrConflict
		}
		v.Published = &Authority{CampaignID: v.ID, Revision: *publication, DraftRevision: *active, Fingerprint: fingerprint(scope, v.ID, *publication, terms), Terms: terms}
	}
	return v, nil
}

// Get reads one exact campaign independently of library pagination. The UUID
// identifies a record only; tenant and country always come from trusted scope.
func (s *Service) Get(ctx context.Context, scope Scope, id string) (Campaign, error) {
	if ctx == nil || !validScope(scope) || !validID(id) {
		return Campaign{}, ErrInvalid
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadOnly})
	if err != nil {
		return Campaign{}, err
	}
	defer tx.Rollback(ctx)
	if err = lock(ctx, tx, scope, false); err != nil {
		return Campaign{}, err
	}
	v, err := scanCampaign(tx.QueryRow(ctx, `SELECT h.id::text,h.revision,h.draft_revision,v.fingerprint,v.terms,h.active_revision,h.publication_revision,p.fingerprint,p.terms,h.updated_at FROM commerce.promotion_campaign_heads h JOIN commerce.promotion_campaign_versions v ON v.campaign_id=h.id AND v.revision=h.draft_revision LEFT JOIN commerce.promotion_campaign_versions p ON p.campaign_id=h.id AND p.revision=h.active_revision WHERE h.id=$3 AND h.tenant_id=$1 AND h.country=$2`, scope.TenantID, scope.Country, id), scope)
	if err != nil {
		return Campaign{}, err
	}
	return v, tx.Commit(ctx)
}
