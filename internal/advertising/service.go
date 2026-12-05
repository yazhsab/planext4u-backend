package advertising

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"io"
	"regexp"
	"strings"
	"time"
)

type Service struct {
	pool          *pgxpool.Pool
	clock         func() time.Time
	options       Options
	proofLifetime time.Duration
}

func NewService(pool *pgxpool.Pool, clock func() time.Time, o Options) (*Service, error) {
	if pool == nil || clock == nil || (len(o.AdmissionKey) != 0 && (len(o.AdmissionKey) < 32 || len(o.AdmissionKey) > 64)) {
		return nil, ErrInvalid
	}
	o.AdmissionKey = append([]byte(nil), o.AdmissionKey...)
	return &Service{pool: pool, clock: clock, options: o, proofLifetime: 24 * time.Hour}, nil
}
func (s *Service) Ready(ctx context.Context) error {
	if ctx == nil {
		return ErrInvalid
	}
	for _, q := range []string{`SELECT id,revision,enabled,snapshot FROM configuration.advertising_placement_policies LIMIT 0`, `SELECT policy_id,revision FROM configuration.advertising_policy_versions LIMIT 0`, `SELECT policy_id,proof,expires_at FROM configuration.advertising_provider_proofs LIMIT 0`, `SELECT active,advertising_allowed,analytics_allowed FROM identity.advertising_subject_authority LIMIT 0`} {
		rows, e := s.pool.Query(ctx, q)
		if e != nil {
			return errors.Join(ErrUnavailable, e)
		}
		rows.Close()
		if e = rows.Err(); e != nil {
			return errors.Join(ErrUnavailable, e)
		}
	}
	var role string
	if e := s.pool.QueryRow(ctx, `SELECT current_user`).Scan(&role); e != nil {
		return errors.Join(ErrUnavailable, e)
	}
	var ready bool
	var e error
	switch role {
	case "planext4u_admin_runtime":
		e = s.pool.QueryRow(ctx, `SELECT (has_table_privilege('configuration.advertising_policy_commands','SELECT') AND has_table_privilege('configuration.advertising_policy_commands','INSERT'))AND (has_table_privilege('configuration.advertising_policy_versions','SELECT') AND has_table_privilege('configuration.advertising_policy_versions','INSERT'))AND (has_table_privilege('configuration.advertising_placement_policies','SELECT') AND has_table_privilege('configuration.advertising_placement_policies','INSERT'))AND has_column_privilege('configuration.advertising_placement_policies','revision','UPDATE')AND (has_table_privilege('configuration.advertising_provider_proofs','SELECT') AND has_table_privilege('configuration.advertising_provider_proofs','INSERT'))AND (has_table_privilege('configuration.advertising_proof_refresh_jobs','SELECT') AND has_table_privilege('configuration.advertising_proof_refresh_jobs','INSERT') AND has_table_privilege('configuration.advertising_proof_refresh_jobs','UPDATE'))AND (has_table_privilege('configuration.advertising_report_imports','SELECT') AND has_table_privilege('configuration.advertising_report_imports','INSERT') AND has_table_privilege('configuration.advertising_report_imports','UPDATE'))AND (has_table_privilege('configuration.advertising_report_batches','SELECT') AND has_table_privilege('configuration.advertising_report_batches','INSERT'))AND (has_table_privilege('configuration.advertising_report_rows','SELECT') AND has_table_privilege('configuration.advertising_report_rows','INSERT'))AND (has_table_privilege('configuration.advertising_client_diagnostics','SELECT') AND has_table_privilege('configuration.advertising_client_diagnostics','DELETE'))AND (has_table_privilege('configuration.advertising_diagnostic_day_budgets','SELECT') AND has_table_privilege('configuration.advertising_diagnostic_day_budgets','DELETE'))`).Scan(&ready)
	case "planext4u_commerce_runtime":
		var sessionReady bool
		if e = s.pool.QueryRow(ctx, `SELECT COALESCE(has_function_privilege(to_regprocedure('identity.advertising_session_allowed(text,text,text,text)'),'EXECUTE'),false)`).Scan(&sessionReady); e != nil || !sessionReady {
			return errors.Join(ErrUnavailable, e)
		}

		e = s.pool.QueryRow(ctx, `SELECT (has_table_privilege('configuration.advertising_client_diagnostics','SELECT') AND has_table_privilege('configuration.advertising_client_diagnostics','INSERT'))AND (has_table_privilege('configuration.advertising_diagnostic_day_budgets','SELECT') AND has_table_privilege('configuration.advertising_diagnostic_day_budgets','INSERT') AND has_table_privilege('configuration.advertising_diagnostic_day_budgets','UPDATE'))`).Scan(&ready)
	default:
		return ErrUnavailable
	}
	if e != nil {
		return errors.Join(ErrUnavailable, e)
	}
	if !ready {
		return ErrUnavailable
	}
	return nil
}

var bannerPlacements = map[string]bool{"HOME_BANNER": true, "SOCIAL_FEED_BANNER": true, "CLASSIFIEDS_BANNER": true, "CATALOG_BANNER": true, "SERVICE_DIRECTORY_BANNER": true}

func validPlacement(name string) bool { return bannerPlacements[name] }

var placementPattern = regexp.MustCompile(`^[A-Z][A-Z0-9_]{2,63}$`)
var unitPattern = regexp.MustCompile(`^ca-app-pub-[0-9]{16}/[0-9]{10}$`)
var versionPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,63}$`)
var hexPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

func validUUID(s string) bool {
	v, e := uuid.Parse(s)
	return e == nil && v != uuid.Nil && v.String() == s
}
func validKey(s string) bool {
	return len(s) >= 8 && len(s) <= 160 && strings.TrimSpace(s) == s && !strings.ContainsAny(s, "\n\r\t\x00")
}
func scopeValid(s Scope, subject bool) bool {
	return validUUID(s.TenantID) && countryPattern.MatchString(s.Country) && s.ApplicationScope == "CUSTOMER" && (!subject || validUUID(s.SubjectID) && validUUID(s.SessionID))
}
func policyTermsValid(p PlacementPolicyInput) bool {
	if p.ExpectedRevision < 0 || p.ApplicationScope != "CUSTOMER" || (p.Platform != "Android" && p.Platform != "iOS") || !validPlacement(p.Placement) || !currencyPattern.MatchString(p.Currency) || !versionPattern.MatchString(p.AdvertisingConsentPolicyVersion) || p.DiagnosticDailyLimit < 0 || p.DiagnosticDailyLimit > 1000000 || p.DiagnosticRetentionDays < 1 || p.DiagnosticRetentionDays > 30 {
		return false
	}
	if p.DiagnosticDailyLimit > 0 && !versionPattern.MatchString(p.AnalyticsConsentPolicyVersion) {
		return false
	}
	if _, e := time.LoadLocation(p.ReportingTimeZone); e != nil || p.ReportingTimeZone == "" {
		return false
	}
	if !p.Enabled && p.PublisherID == "" && p.AppID == "" && p.AdUnitID == "" && p.Format == "" {
		return true
	}
	if !publisherPattern.MatchString(p.PublisherID) || !appPattern.MatchString(p.AppID) || !unitPattern.MatchString(p.AdUnitID) || p.AppID[7:27] != p.PublisherID || p.AdUnitID[7:27] != p.PublisherID {
		return false
	}
	switch p.Format {
	case "BANNER":
		return true
	}
	return false
}
func digest(v any) string {
	b, _ := json.Marshal(v)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}
func decode(raw []byte, v any) error {
	if len(raw) == 0 || len(raw) > 16384 {
		return ErrInvalid
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(v) != nil || d.Decode(new(any)) != io.EOF {
		return ErrInvalid
	}
	return nil
}
func adLock(ctx context.Context, tx pgx.Tx, t, c string, shared bool) error {
	q := `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`
	if shared {
		q = `SELECT pg_advisory_xact_lock_shared(hashtextextended($1,0))`
	}
	_, e := tx.Exec(ctx, q, "advertising:"+t+":"+c)
	return e
}
func adNow(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}) (time.Time, error) {
	var now time.Time
	e := q.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now)
	return now.UTC(), e
}
func loadPolicy(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, tenant, country, id string) (PlacementPolicy, error) {
	var raw []byte
	var p PlacementPolicy
	var revision int64
	var enabled bool
	var platform, appScope, placement string
	e := q.QueryRow(ctx, `SELECT snapshot,revision,enabled,platform,application_scope,placement FROM configuration.advertising_placement_policies WHERE id=$1 AND tenant_id=$2 AND country=$3`, id, tenant, country).Scan(&raw, &revision, &enabled, &platform, &appScope, &placement)
	if errors.Is(e, pgx.ErrNoRows) {
		return p, ErrNotFound
	}
	if e != nil {
		return p, e
	}
	if json.Unmarshal(raw, &p) != nil || p.ID != id || p.TenantID != tenant || p.Country != country || !policyTermsValid(p.Terms) || p.Revision != revision || p.Terms.ExpectedRevision != revision-1 || p.Terms.Enabled != enabled || p.Terms.Platform != platform || p.Terms.ApplicationScope != appScope || p.Terms.Placement != placement {
		return p, ErrUnavailable
	}
	return p, nil
}
func proofMatches(p PlacementPolicyInput, v PlacementVerification) bool {
	return v.PublisherID == p.PublisherID && v.AppID == p.AppID && v.AdUnitID == p.AdUnitID && v.Platform == p.Platform && v.Format == p.Format && v.Currency == p.Currency && v.ReportingTimeZone == p.ReportingTimeZone && hexPattern.MatchString(v.EvidenceSHA256)
}
func (s *Service) verify(ctx context.Context, p PlacementPolicyInput) (PlacementVerification, error) {
	v, ok := s.options.Provider.(PlacementVerifier)
	if !ok {
		return PlacementVerification{}, ErrProviderUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	proof, e := v.VerifyPlacement(ctx, p)
	if e != nil || !proofMatches(p, proof) {
		return PlacementVerification{}, errors.Join(ErrProviderUnavailable, e)
	}
	return proof, nil
}
func commandReplay(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, a Authorization, fp string) (bool, error) {
	var actual string
	e := q.QueryRow(ctx, `SELECT fingerprint FROM configuration.advertising_policy_commands WHERE change_id=$1 AND tenant_id=$2 AND country=$3`, a.ChangeID, a.TenantID, a.Country).Scan(&actual)
	if errors.Is(e, pgx.ErrNoRows) {
		return false, nil
	}
	if e != nil {
		return false, e
	}
	if actual != fp {
		return false, ErrConflict
	}
	return true, nil
}
func (s *Service) Apply(ctx context.Context, a Authorization, action, target string, raw json.RawMessage) (result error) {
	defer func() {
		var pg *pgconn.PgError
		if errors.As(result, &pg) && (pg.Code == "23505" || pg.Code == "23503" || pg.Code == "23514" || pg.Code == "P0001") {
			result = ErrConflict
		}
	}()

	if ctx == nil || !validUUID(a.TenantID) || !countryPattern.MatchString(a.Country) || !validUUID(a.RequestedBy) || !validUUID(a.ApprovedBy) || a.RequestedBy == a.ApprovedBy || !validKey(a.ChangeID) || len(strings.TrimSpace(a.Reason)) < 8 || len(a.Reason) > 500 {
		return ErrForbidden
	}
	var input PlacementPolicyInput
	if action != PublishPlacement || !validUUID(target) || decode(raw, &input) != nil || !policyTermsValid(input) {
		return ErrInvalid
	}
	fp := digest(struct {
		Authorization  Authorization
		Action, Target string
		Input          PlacementPolicyInput
	}{a, action, target, input})
	if replay, e := commandReplay(ctx, s.pool, a, fp); e != nil || replay {
		return e
	}
	var proof PlacementVerification
	var e error
	if input.Enabled {
		proof, e = s.verify(ctx, input)
		if e != nil {
			return e
		}
	}
	tx, e := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if e != nil {
		return e
	}
	defer tx.Rollback(ctx)
	if e = adLock(ctx, tx, a.TenantID, a.Country, false); e != nil {
		return e
	}
	if replay, e := commandReplay(ctx, tx, a, fp); e != nil || replay {
		return e
	}
	now, e := adNow(ctx, tx)
	if e != nil {
		return e
	}
	existing, e := loadPolicy(ctx, tx, a.TenantID, a.Country, target)
	if e != nil && !errors.Is(e, ErrNotFound) {
		return e
	}
	if errors.Is(e, ErrNotFound) {
		if input.ExpectedRevision != 0 {
			return ErrConflict
		}
	} else if existing.Revision != input.ExpectedRevision || existing.Terms.Platform != input.Platform || existing.Terms.ApplicationScope != input.ApplicationScope || existing.Terms.Placement != input.Placement {
		return ErrConflict
	}
	revision := input.ExpectedRevision + 1
	p := PlacementPolicy{ID: target, TenantID: a.TenantID, Country: a.Country, Revision: revision, Terms: input, CreatedAt: now}
	snapshot, _ := json.Marshal(p)
	if _, e = tx.Exec(ctx, `INSERT INTO configuration.advertising_policy_commands(change_id,tenant_id,country,requested_by,approved_by,policy_id,fingerprint,reason,created_at)VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, a.ChangeID, a.TenantID, a.Country, a.RequestedBy, a.ApprovedBy, target, fp, a.Reason, now); e != nil {
		return e
	}
	if existing.ID == "" {
		_, e = tx.Exec(ctx, `INSERT INTO configuration.advertising_placement_policies(id,tenant_id,country,platform,application_scope,placement,revision,enabled,snapshot)VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, target, a.TenantID, a.Country, input.Platform, input.ApplicationScope, input.Placement, revision, input.Enabled, snapshot)
	} else {
		_, e = tx.Exec(ctx, `UPDATE configuration.advertising_placement_policies SET revision=$2,enabled=$3,snapshot=$4 WHERE id=$1`, target, revision, input.Enabled, snapshot)
	}
	if e != nil {
		return e
	}
	if _, e = tx.Exec(ctx, `INSERT INTO configuration.advertising_policy_versions(policy_id,revision,snapshot,change_id,requested_by,approved_by,created_at)VALUES($1,$2,$3,$4,$5,$6,$7)`, target, revision, snapshot, a.ChangeID, a.RequestedBy, a.ApprovedBy, now); e != nil {
		return e
	}
	if input.Enabled {
		if e = appendProof(ctx, tx, p, proof, now, s.proofLifetime); e != nil {
			return e
		}
	}
	_, e = tx.Exec(ctx, `INSERT INTO configuration.advertising_proof_refresh_jobs(policy_id,policy_revision,next_attempt_at)VALUES($1,$2,$3)ON CONFLICT(policy_id)DO UPDATE SET policy_revision=excluded.policy_revision,next_attempt_at=excluded.next_attempt_at,lease_token=NULL,lease_until=NULL,attempts=0,last_error=''`, target, revision, now.Add(23*time.Hour))
	if e != nil {
		return e
	}
	return tx.Commit(ctx)
}
func appendProof(ctx context.Context, tx pgx.Tx, p PlacementPolicy, v PlacementVerification, now time.Time, lifetime time.Duration) error {
	raw, _ := json.Marshal(v)
	_, e := tx.Exec(ctx, `INSERT INTO configuration.advertising_provider_proofs(id,policy_id,policy_revision,terms_fingerprint,proof,evidence_sha256,observed_at,expires_at)VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, uuid.NewString(), p.ID, p.Revision, digest(p.Terms), raw, v.EvidenceSHA256, now, now.Add(lifetime))
	return e
}
