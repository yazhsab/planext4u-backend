package promotions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Service struct {
	pool  *pgxpool.Pool
	clock func() time.Time
}
type MutationGuard func(context.Context, pgx.Tx) error

func NewService(pool *pgxpool.Pool, clock func() time.Time) (*Service, error) {
	if pool == nil || clock == nil {
		return nil, ErrInvalid
	}
	return &Service{pool, clock}, nil
}
func lock(ctx context.Context, tx pgx.Tx, s Scope, exclusive bool) error {
	q := `SELECT pg_advisory_xact_lock_shared(hashtextextended($1,0))`
	if exclusive {
		q = `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`
	}
	_, e := tx.Exec(ctx, q, "promotions:"+s.TenantID+":"+s.Country)
	return e
}
func (s *Service) Ready(ctx context.Context) error {
	if e := s.ReaderReady(ctx); e != nil {
		return e
	}
	for _, query := range []string{`SELECT id,revision,draft_revision,active_revision,publication_revision FROM commerce.promotion_campaign_heads LIMIT 0`, `SELECT campaign_id,revision,terms,fingerprint FROM commerce.promotion_campaign_versions LIMIT 0`, `SELECT change_id,fingerprint FROM commerce.promotion_campaign_commands LIMIT 0`} {
		rows, e := s.pool.Query(ctx, query)
		if e != nil {
			return e
		}
		rows.Close()
		if e = rows.Err(); e != nil {
			return e
		}
	}
	var ok bool
	e := s.pool.QueryRow(ctx, `SELECT has_table_privilege(current_user,'commerce.promotion_campaign_heads','INSERT') AND has_table_privilege(current_user,'commerce.promotion_campaign_heads','UPDATE') AND has_table_privilege(current_user,'commerce.promotion_campaign_versions','INSERT') AND has_table_privilege(current_user,'commerce.promotion_campaign_commands','INSERT')`).Scan(&ok)
	if e != nil {
		return e
	}
	if !ok {
		return ErrForbidden
	}
	return nil
}
func (s *Service) ReaderReady(ctx context.Context) error {
	for _, q := range []string{`SELECT campaign_id,tenant_id,country,revision,draft_revision,terms,fingerprint FROM commerce.promotion_discount_authority LIMIT 0`, `SELECT tenant_id,country FROM commerce.promotion_publication_scopes LIMIT 0`} {
		r, e := s.pool.Query(ctx, q)
		if e != nil {
			return e
		}
		r.Close()
		if e = r.Err(); e != nil {
			return e
		}
	}
	var guarded bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_trigger WHERE tgrelid='commerce.checkout_place_intents'::regclass AND tgname='promotion_checkout_authorization' AND tgenabled='O')`).Scan(&guarded); err != nil {
		return err
	}
	if !guarded {
		return ErrForbidden
	}
	return nil
}

// Apply requires a trusted live-policy guard on the SAME owner transaction.
// The guard rechecks current permissions/MFA after lock waits and immediately
// before writes. Exact original command replay precedes mutable source checks.
func (s *Service) Apply(ctx context.Context, a Authorization, action, target string, raw []byte, guard MutationGuard) error {
	if ctx == nil || !validScope(a.Scope) || !actorPattern.MatchString(a.ChangeID) || !validID(target) || !actorPattern.MatchString(a.RequestedBy) || !actorPattern.MatchString(a.ApprovedBy) || len(a.Reason) < 8 || len(a.Reason) > 500 || guard == nil || (action != Upsert && action != Activate && action != Pause) || (action != Upsert && a.RequestedBy == a.ApprovedBy) {
		return ErrForbidden
	}
	var command any
	var draft DraftInput
	var publish PublishInput
	var pause PauseInput
	switch action {
	case Upsert:
		if !decode(raw, &draft, "expected_revision", "terms") {
			return ErrInvalid
		}
		var fields struct {
			Terms json.RawMessage `json:"terms"`
		}
		_ = json.Unmarshal(raw, &fields)
		if !decode(fields.Terms, &draft.Terms, "code", "title", "currency", "minimum_subtotal_minor", "discount_basis_points", "maximum_discount_minor", "starts_at", "ends_at") {
			return ErrInvalid
		}
		draft.Terms = normalize(draft.Terms)
		if draft.ExpectedRevision < 0 || !validTerms(a.Scope, draft.Terms) {
			return ErrInvalid
		}
		command = draft
	case Activate:
		if !decode(raw, &publish, "expected_revision", "expected_draft_revision", "draft_fingerprint") || publish.ExpectedRevision < 1 || publish.ExpectedDraftRevision < 1 || len(publish.DraftFingerprint) != 64 {
			return ErrInvalid
		}
		command = publish
	case Pause:
		if !decode(raw, &pause, "expected_revision") || pause.ExpectedRevision < 1 {
			return ErrInvalid
		}
		command = pause
	}
	fp := digest(struct {
		Scope          Scope
		Action, Target string
		Payload        any
	}{a.Scope, action, target, command})
	tx, e := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if e != nil {
		return e
	}
	defer tx.Rollback(ctx)
	if e = lock(ctx, tx, a.Scope, true); e != nil {
		return e
	}
	var original string
	e = tx.QueryRow(ctx, `SELECT fingerprint FROM commerce.promotion_campaign_commands WHERE change_id=$1`, a.ChangeID).Scan(&original)
	if e == nil {
		if original != fp {
			return ErrConflict
		}
		return nil
	}
	if !errors.Is(e, pgx.ErrNoRows) {
		return e
	}
	if e = guard(ctx, tx); e != nil {
		return e
	}
	var revision, draftRevision int64
	var code string
	e = tx.QueryRow(ctx, `SELECT revision,draft_revision,code FROM commerce.promotion_campaign_heads WHERE id=$1 AND tenant_id=$2 AND country=$3 FOR UPDATE`, target, a.TenantID, a.Country).Scan(&revision, &draftRevision, &code)
	if e != nil && !errors.Is(e, pgx.ErrNoRows) {
		return e
	}
	exists := e == nil
	var now time.Time
	if e = tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); e != nil {
		return e
	}
	if app := s.clock().UTC(); app.After(now) {
		now = app
	}
	switch action {
	case Upsert:
		if revision != draft.ExpectedRevision || exists && code != draft.Terms.Code {
			return ErrConflict
		}
		if !exists {
			_, e = tx.Exec(ctx, `INSERT INTO commerce.promotion_campaign_heads(id,tenant_id,country,code,revision,draft_revision,updated_at)VALUES($1,$2,$3,$4,0,0,$5)`, target, a.TenantID, a.Country, draft.Terms.Code, now)
			if e != nil {
				return fmt.Errorf("create promotion campaign: %w", e)
			}
		}
		if e = guard(ctx, tx); e != nil {
			return e
		}
		body, _ := json.Marshal(draft.Terms)
		revision++
		_, e = tx.Exec(ctx, `INSERT INTO commerce.promotion_campaign_versions(campaign_id,revision,terms,fingerprint,created_by,created_at)VALUES($1,$2,$3,$4,$5,$6)`, target, revision, body, fingerprint(a.Scope, target, revision, draft.Terms), a.RequestedBy, now)
		if e != nil {
			return e
		}
		_, e = tx.Exec(ctx, `UPDATE commerce.promotion_campaign_heads SET revision=$2,draft_revision=$2,updated_at=$3 WHERE id=$1`, target, revision, now)
	case Activate:
		if !exists || revision != publish.ExpectedRevision || draftRevision != publish.ExpectedDraftRevision {
			return ErrConflict
		}
		var body []byte
		var saved string
		if e = tx.QueryRow(ctx, `SELECT terms,fingerprint FROM commerce.promotion_campaign_versions WHERE campaign_id=$1 AND revision=$2`, target, draftRevision).Scan(&body, &saved); e != nil {
			return e
		}
		var terms Terms
		if json.Unmarshal(body, &terms) != nil || !validTerms(a.Scope, terms) || terms.Code != code || saved != fingerprint(a.Scope, target, draftRevision, terms) || saved != publish.DraftFingerprint {
			return ErrConflict
		}
		if e = guard(ctx, tx); e != nil {
			return e
		}
		var check time.Time
		if e = tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&check); e != nil {
			return e
		}
		if now.After(check) {
			check = now
		}
		if !check.Before(terms.EndsAt) {
			return ErrInactive
		}
		_, e = tx.Exec(ctx, `UPDATE commerce.promotion_campaign_heads SET revision=revision+1,active_revision=draft_revision,publication_revision=revision+1,updated_at=$2 WHERE id=$1`, target, check)
	case Pause:
		if !exists || revision != pause.ExpectedRevision {
			return ErrConflict
		}
		if e = guard(ctx, tx); e != nil {
			return e
		}
		_, e = tx.Exec(ctx, `UPDATE commerce.promotion_campaign_heads SET revision=revision+1,active_revision=NULL,updated_at=$2 WHERE id=$1`, target, now)
	}
	if e != nil {
		return e
	}
	_, e = tx.Exec(ctx, `INSERT INTO commerce.promotion_campaign_commands(change_id,tenant_id,country,campaign_id,action,fingerprint,requested_by,approved_by,reason,created_at)VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,clock_timestamp())`, a.ChangeID, a.TenantID, a.Country, target, action, fp, a.RequestedBy, a.ApprovedBy, a.Reason)
	if e != nil {
		return e
	}
	return tx.Commit(ctx)
}
