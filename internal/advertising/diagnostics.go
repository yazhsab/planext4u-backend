package advertising

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"strings"
	"time"
)

type admission struct {
	Version, Tenant, Country, Scope, Subject, Session, Policy, Platform, Placement, Day, Nonce string
	Revision, AdvertisingConsent, AnalyticsConsent, Issued, Expires                            int64
}
type adSubject struct {
	Active, Advertising, Analytics       bool
	AdvertisingVersion, AnalyticsVersion int64
	AdvertisingPolicy, AnalyticsPolicy   string
}

func subject(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, scope Scope) (adSubject, error) {
	var s adSubject
	e := q.QueryRow(ctx, `SELECT active,advertising_allowed,advertising_consent_version,advertising_policy_version,analytics_allowed,analytics_consent_version,analytics_policy_version FROM identity.advertising_subject_authority WHERE tenant_id=$1 AND identity_id=$2 AND identity.advertising_session_allowed($1,$3,$2,$4)`, scope.TenantID, scope.SubjectID, scope.Country, scope.SessionID).Scan(&s.Active, &s.Advertising, &s.AdvertisingVersion, &s.AdvertisingPolicy, &s.Analytics, &s.AnalyticsVersion, &s.AnalyticsPolicy)
	if errors.Is(e, pgx.ErrNoRows) {
		return s, ErrForbidden
	}
	if e != nil {
		return s, errors.Join(ErrUnavailable, e)
	}
	if !s.Active {
		return s, ErrForbidden
	}
	return s, nil
}
func (s *Service) opaque(domain, value string) string {
	h := hmac.New(sha256.New, s.options.AdmissionKey)
	h.Write([]byte(domain + "\x00" + value))
	return hex.EncodeToString(h.Sum(nil))
}
func (s *Service) sessionHash(scope Scope) string {
	return s.opaque("advertising-session", scope.TenantID+":"+scope.Country+":"+scope.SubjectID+":"+scope.SessionID)
}
func (s *Service) actorHash(scope Scope) string {
	return s.opaque("advertising-actor", scope.TenantID+":"+scope.Country+":"+scope.ApplicationScope+":"+scope.SubjectID)
}
func (s *Service) rate(ctx context.Context, scope Scope, prefix string) error {
	if s.options.DiagnosticLimiter == nil || len(s.options.AdmissionKey) == 0 {
		return ErrUnavailable
	}
	yes, _, e := s.options.DiagnosticLimiter.Allow(ctx, prefix+":"+s.actorHash(scope))
	if e != nil {
		return errors.Join(ErrUnavailable, e)
	}
	if !yes {
		return ErrRateLimited
	}
	return nil
}
func (s *Service) sign(a admission) string {
	b, _ := json.Marshal(a)
	p := base64.RawURLEncoding.EncodeToString(b)
	return p + "." + s.opaque("advertising-admission", p)
}
func (s *Service) readAdmission(token string) (admission, error) {
	var a admission
	if len(token) > 4096 || len(s.options.AdmissionKey) == 0 {
		return a, ErrForbidden
	}
	parts := strings.Split(token, ".")
	if len(parts) != 2 || !hmac.Equal([]byte(parts[1]), []byte(s.opaque("advertising-admission", parts[0]))) {
		return a, ErrForbidden
	}
	b, e := base64.RawURLEncoding.DecodeString(parts[0])
	if e != nil || json.Unmarshal(b, &a) != nil || a.Version != "advertising-diagnostic-v1" || !validUUID(a.Nonce) || (a.Expires-a.Issued < 1 || a.Expires-a.Issued > 300) {
		return a, ErrForbidden
	}
	return a, nil
}
func currentProof(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, p PlacementPolicy, now time.Time) (bool, error) {
	var raw []byte
	var fp string
	var observed, expires time.Time
	e := q.QueryRow(ctx, `SELECT proof,terms_fingerprint,observed_at,expires_at FROM configuration.advertising_provider_proofs WHERE policy_id=$1 AND policy_revision=$2 ORDER BY observed_at DESC,id DESC LIMIT 1`, p.ID, p.Revision).Scan(&raw, &fp, &observed, &expires)
	if errors.Is(e, pgx.ErrNoRows) {
		return false, nil
	}
	if e != nil {
		return false, e
	}
	var v PlacementVerification
	if json.Unmarshal(raw, &v) != nil || fp != digest(p.Terms) || !proofMatches(p.Terms, v) || observed.Before(p.CreatedAt) || observed.After(now) || !now.Before(expires) {
		return false, nil
	}
	return true, nil
}
func (s *Service) Placement(ctx context.Context, scope Scope, platform, name string) (Placement, error) {
	out := Placement{ApplicationScope: scope.ApplicationScope, Platform: platform, Placement: name, Reason: "UNCONFIGURED"}
	if ctx == nil || !scopeValid(scope, true) || (platform != "Android" && platform != "iOS") || !validPlacement(name) {
		return out, ErrInvalid
	}
	tx, e := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if e != nil {
		return out, e
	}
	defer tx.Rollback(ctx)
	if _, e = tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended($1,0))`, "commercialgeo:"+scope.TenantID); e != nil {
		return out, e
	}
	if e = adLock(ctx, tx, scope.TenantID, scope.Country, true); e != nil {
		return out, e
	}
	actor, e := subject(ctx, tx, scope)
	if e != nil {
		return out, e
	}
	var id string
	e = tx.QueryRow(ctx, `SELECT id::text FROM configuration.advertising_placement_policies WHERE tenant_id=$1 AND country=$2 AND platform=$3 AND application_scope=$4 AND placement=$5`, scope.TenantID, scope.Country, platform, scope.ApplicationScope, name).Scan(&id)
	if errors.Is(e, pgx.ErrNoRows) {
		return out, nil
	}
	if e != nil {
		return out, e
	}
	p, e := loadPolicy(ctx, tx, scope.TenantID, scope.Country, id)
	if e != nil {
		return out, e
	}
	out.PolicyID, out.Revision = p.ID, p.Revision
	if !p.Terms.Enabled {
		out.Reason = "DISABLED"
		return out, nil
	}
	now, e := adNow(ctx, tx)
	if e != nil {
		return out, e
	}
	proof, e := currentProof(ctx, tx, p, now)
	if e != nil {
		return out, e
	}
	if !proof {
		out.Reason = "PROVIDER_VERIFICATION_REQUIRED"
		return out, nil
	}
	actor, e = subject(ctx, tx, scope)
	if e != nil {
		return out, e
	}
	out.RequiredAdvertisingConsentVersion = p.Terms.AdvertisingConsentPolicyVersion
	if !actor.Advertising || actor.AdvertisingPolicy != p.Terms.AdvertisingConsentPolicyVersion {
		out.Reason = "ADVERTISING_CONSENT_REQUIRED"
		return out, nil
	}
	admitted := false
	if actor.Analytics && actor.AnalyticsPolicy == p.Terms.AnalyticsConsentPolicyVersion && p.Terms.DiagnosticDailyLimit > 0 && len(s.options.AdmissionKey) > 0 && s.options.DiagnosticLimiter != nil {
		// No external limiter I/O under authority locks. Every successful or
		// denied outcome is followed by a new current-authority decision.
		if e = tx.Commit(ctx); e != nil {
			return Placement{}, e
		}
		rateErr := s.rate(ctx, scope, "admission")
		if rateErr != nil && !errors.Is(rateErr, ErrRateLimited) {
			return Placement{}, rateErr
		}
		admitted = rateErr == nil
		expectedRevision := p.Revision
		tx, e = s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
		if e != nil {
			return Placement{}, e
		}
		defer tx.Rollback(ctx)
		if _, e = tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended($1,0))`, "commercialgeo:"+scope.TenantID); e != nil {
			return Placement{}, e
		}
		if e = adLock(ctx, tx, scope.TenantID, scope.Country, true); e != nil {
			return Placement{}, e
		}
		p, e = loadPolicy(ctx, tx, scope.TenantID, scope.Country, p.ID)
		if e != nil {
			return Placement{}, e
		}
		if p.Revision != expectedRevision || !p.Terms.Enabled {
			return Placement{}, ErrConflict
		}
		now, e = adNow(ctx, tx)
		if e != nil {
			return Placement{}, e
		}
		proof, e = currentProof(ctx, tx, p, now)
		if e != nil {
			return Placement{}, e
		}
		if !proof {
			out.Reason = "PROVIDER_VERIFICATION_REQUIRED"
			return out, nil
		}
		actor, e = subject(ctx, tx, scope)
		if e != nil {
			return Placement{}, e
		}
		if !actor.Advertising || actor.AdvertisingPolicy != p.Terms.AdvertisingConsentPolicyVersion {
			out.Reason = "ADVERTISING_CONSENT_REQUIRED"
			return out, nil
		}
	}
	var proofExpires time.Time
	if e = tx.QueryRow(ctx, `SELECT expires_at FROM configuration.advertising_provider_proofs WHERE policy_id=$1 AND policy_revision=$2 ORDER BY observed_at DESC,id DESC LIMIT 1`, p.ID, p.Revision).Scan(&proofExpires); e != nil {
		return Placement{}, e
	}
	expires := now.Add(5 * time.Minute)
	if proofExpires.Before(expires) {
		expires = proofExpires
	}
	out.Enabled, out.Reason, out.AppID, out.AdUnitID, out.Format = true, "ENABLED", p.Terms.AppID, p.Terms.AdUnitID, p.Terms.Format
	out.ValidUntil = &expires
	if admitted && actor.Analytics && actor.AnalyticsPolicy == p.Terms.AnalyticsConsentPolicyVersion && expires.Unix() > now.Unix() {
		out.DiagnosticsAllowed = true
		out.AdmissionExpiresAt = &expires
		out.AdmissionToken = s.sign(admission{Version: "advertising-diagnostic-v1", Tenant: scope.TenantID, Country: scope.Country, Scope: scope.ApplicationScope, Subject: s.actorHash(scope), Session: s.sessionHash(scope), Policy: p.ID, Revision: p.Revision, Platform: platform, Placement: name, Day: now.Format(time.DateOnly), Nonce: uuid.NewString(), AdvertisingConsent: actor.AdvertisingVersion, AnalyticsConsent: actor.AnalyticsVersion, Issued: now.Unix(), Expires: expires.Unix()})
	}
	return out, nil
}

func lockDiagnosticDay(ctx context.Context, tx pgx.Tx, policyID, day string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "advertising:diagnostic-day:"+policyID+":"+day)
	return err
}

func (s *Service) RecordDiagnostic(ctx context.Context, scope Scope, input DiagnosticInput) (DiagnosticReceipt, error) {
	out := DiagnosticReceipt{Basis: "UNVERIFIED_SDK_DIAGNOSTIC"}
	if ctx == nil || !scopeValid(scope, true) {
		return out, ErrInvalid
	}
	switch input.EventKind {
	case "REQUESTED", "LOADED", "IMPRESSION", "CLICK", "LOAD_FAILED":
	default:
		return out, ErrInvalid
	}
	a, e := s.readAdmission(input.AdmissionToken)
	if e != nil {
		return out, e
	}
	if a.Tenant != scope.TenantID || a.Country != scope.Country || a.Scope != scope.ApplicationScope || a.Subject != s.actorHash(scope) || a.Session != s.sessionHash(scope) {
		return out, ErrForbidden
	}
	if e = s.rate(ctx, scope, "diagnostic"); e != nil {
		return out, e
	}
	tx, e := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if e != nil {
		return out, e
	}
	defer tx.Rollback(ctx)
	if _, e = tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended($1,0))`, "commercialgeo:"+scope.TenantID); e != nil {
		return out, e
	}
	if e = adLock(ctx, tx, scope.TenantID, scope.Country, true); e != nil {
		return out, e
	}
	// Keep placement and proof changes outside the write while serializing
	// deduplication and all revisions of this policy's daily budget together.
	if e = lockDiagnosticDay(ctx, tx, a.Policy, a.Day); e != nil {
		return out, e
	}
	now, e := adNow(ctx, tx)
	if e != nil {
		return out, e
	}
	if now.Unix() < a.Issued || now.Unix() >= a.Expires || a.Day != now.Format(time.DateOnly) {
		return out, ErrForbidden
	}
	p, e := loadPolicy(ctx, tx, scope.TenantID, scope.Country, a.Policy)
	if e != nil {
		return out, e
	}
	if !p.Terms.Enabled || p.Revision != a.Revision || p.Terms.ApplicationScope != a.Scope || p.Terms.Platform != a.Platform || p.Terms.Placement != a.Placement {
		return out, ErrConflict
	}
	proof, e := currentProof(ctx, tx, p, now)
	if e != nil {
		return out, e
	}
	if !proof {
		return out, ErrUnavailable
	}
	actor, e := subject(ctx, tx, scope)
	if e != nil {
		return out, e
	}
	if !actor.Advertising || !actor.Analytics || actor.AdvertisingVersion != a.AdvertisingConsent || actor.AnalyticsVersion != a.AnalyticsConsent || actor.AdvertisingPolicy != p.Terms.AdvertisingConsentPolicyVersion || actor.AnalyticsPolicy != p.Terms.AnalyticsConsentPolicyVersion {
		return out, ErrForbidden
	}
	day := now.Format(time.DateOnly)
	key := s.opaque("advertising-dedup", digest(struct {
		Tenant, Country, Scope, Policy, Day, Nonce, Kind string
		Revision                                         int64
	}{a.Tenant, a.Country, a.Scope, a.Policy, a.Day, a.Nonce, input.EventKind, a.Revision}))
	var replay bool
	if e = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM configuration.advertising_client_diagnostics WHERE dedup_key=$1)`, key).Scan(&replay); e != nil {
		return out, e
	}
	if replay {
		out.Recorded, out.Replay, out.ObservedDay = true, true, day
		return out, nil
	}
	if _, e = tx.Exec(ctx, `INSERT INTO configuration.advertising_diagnostic_day_budgets(policy_id,policy_revision,observed_day,used)VALUES($1,$2,$3,0)ON CONFLICT DO NOTHING`, p.ID, p.Revision, day); e != nil {
		return out, e
	}
	var used int64
	if e = tx.QueryRow(ctx, `SELECT COALESCE(sum(used),0)FROM configuration.advertising_diagnostic_day_budgets WHERE policy_id=$1 AND observed_day=$2`, p.ID, day).Scan(&used); e != nil {
		return out, e
	}
	if used >= p.Terms.DiagnosticDailyLimit {
		return out, ErrRateLimited
	}
	result, e := tx.Exec(ctx, `UPDATE configuration.advertising_diagnostic_day_budgets SET used=used+1 WHERE policy_id=$1 AND policy_revision=$2 AND observed_day=$3 AND used<$4`, p.ID, p.Revision, day, p.Terms.DiagnosticDailyLimit)
	if e != nil {
		return out, e
	}
	if result.RowsAffected() != 1 {
		return out, ErrRateLimited
	}
	if _, e = tx.Exec(ctx, `INSERT INTO configuration.advertising_client_diagnostics(dedup_key,tenant_id,country,policy_id,policy_revision,event_kind,observed_day,received_at,retain_until)VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, key, scope.TenantID, scope.Country, p.ID, p.Revision, input.EventKind, day, now, now.Add(time.Duration(p.Terms.DiagnosticRetentionDays)*24*time.Hour)); e != nil {
		return out, e
	}
	if e = tx.Commit(ctx); e != nil {
		return out, e
	}
	out.Recorded, out.ObservedDay = true, day
	return out, nil
}
func (s *Service) PurgeDiagnostics(ctx context.Context, scope Scope, limit int) (int, error) {
	if ctx == nil || !scopeValid(scope, false) || limit < 1 || limit > 1000 {
		return 0, ErrInvalid
	}
	tag, e := s.pool.Exec(ctx, `WITH expired AS(SELECT dedup_key FROM configuration.advertising_client_diagnostics WHERE tenant_id=$1 AND country=$2 AND retain_until<=clock_timestamp()ORDER BY retain_until,dedup_key LIMIT $3)DELETE FROM configuration.advertising_client_diagnostics d USING expired e WHERE d.dedup_key=e.dedup_key`, scope.TenantID, scope.Country, limit)
	if e != nil {
		return 0, e
	}
	_, e = s.pool.Exec(ctx, `WITH old AS(SELECT b.policy_id,b.policy_revision,b.observed_day FROM configuration.advertising_diagnostic_day_budgets b JOIN configuration.advertising_placement_policies p ON p.id=b.policy_id WHERE p.tenant_id=$1 AND p.country=$2 AND b.observed_day<(clock_timestamp()AT TIME ZONE 'UTC')::date AND NOT EXISTS(SELECT 1 FROM configuration.advertising_client_diagnostics d WHERE d.policy_id=b.policy_id AND d.policy_revision=b.policy_revision AND d.observed_day=b.observed_day)ORDER BY b.observed_day,b.policy_id LIMIT $3)DELETE FROM configuration.advertising_diagnostic_day_budgets b USING old o WHERE b.policy_id=o.policy_id AND b.policy_revision=o.policy_revision AND b.observed_day=o.observed_day`, scope.TenantID, scope.Country, limit)
	return int(tag.RowsAffected()), e
}

// PurgeExpiredDiagnostics discovers only bounded expired anonymous scopes.
// Release the reader before deleting so a one-connection owner pool is safe.
func (s *Service) PurgeExpiredDiagnostics(ctx context.Context, limit int) (int, error) {
	if ctx == nil || limit < 1 || limit > 1000 {
		return 0, ErrInvalid
	}
	rows, e := s.pool.Query(ctx, `SELECT tenant_id::text,country FROM configuration.advertising_client_diagnostics WHERE retain_until<=clock_timestamp() GROUP BY tenant_id,country ORDER BY tenant_id,country LIMIT 32`)
	if e != nil {
		return 0, e
	}
	scopes := []Scope{}
	for rows.Next() {
		v := Scope{ApplicationScope: "CUSTOMER"}
		if e = rows.Scan(&v.TenantID, &v.Country); e != nil {
			rows.Close()
			return 0, e
		}
		scopes = append(scopes, v)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return 0, e
	}
	total := 0
	for _, scope := range scopes {
		n, e := s.PurgeDiagnostics(ctx, scope, limit-total)
		total += n
		if e != nil {
			return total, e
		}
		if total >= limit {
			break
		}
	}
	return total, nil
}
