package onboardingreward

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/financial"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

type PolicyService struct {
	pool  *pgxpool.Pool
	clock func() time.Time
}

func NewPolicyService(pool *pgxpool.Pool, clock func() time.Time) (*PolicyService, error) {
	if pool == nil || clock == nil {
		return nil, ErrInvalid
	}
	return &PolicyService{pool, clock}, nil
}
func validID(v string) bool {
	u, e := uuid.Parse(v)
	return e == nil && u != uuid.Nil && u.String() == v
}
func validCountry(v string) bool { return v == "IN" || v == "NG" }
func hash(v any) string {
	raw, _ := json.Marshal(v)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
func decode(raw []byte, v any) bool {
	if len(raw) > 65536 {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	return d.Decode(v) == nil && d.Decode(new(any)) == io.EOF
}
func validPolicy(v PolicyInput) bool {
	if v.ExpectedRevision < 0 || !regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`).MatchString(v.Version) {
		return false
	}
	for _, n := range []int64{v.WelcomePoints, v.ReferralSenderPoints, v.ReferralRecipientPoints} {
		if n < 0 || n > financial.MaxSafeMinor {
			return false
		}
	}
	if (v.ReferralSenderPoints == 0) != (v.ReferralRecipientPoints == 0) || v.WelcomePoints > financial.MaxSafeMinor-v.ReferralRecipientPoints {
		return false
	}
	if v.Active && v.WelcomePoints == 0 && v.ReferralSenderPoints == 0 {
		return false
	}
	validExpiry := func(points, seconds int64) bool {
		return points == 0 && seconds == 0 || points > 0 && seconds >= 1 && seconds <= 3*365*24*60*60
	}
	return validExpiry(v.WelcomePoints, v.WelcomeExpirySeconds) && validExpiry(v.ReferralRecipientPoints, v.ReferralExpirySeconds) && ((v.WelcomePoints == 0 && v.WelcomeDeviceAccountLimit == 0) || (v.WelcomePoints > 0 && v.WelcomeDeviceAccountLimit >= 1 && v.WelcomeDeviceAccountLimit <= 100))
}

// The global geography lock always precedes registration reward authorization.
// Read/credit paths use a shared geography lock; policy/identity writers use its
// exclusive variant. No provider or remote service is called under these locks.
func scopeLock(ctx context.Context, tx pgx.Tx, tenant string, write bool) error {
	fn := "pg_advisory_xact_lock_shared"
	if write {
		fn = "pg_advisory_xact_lock"
	}
	if _, e := tx.Exec(ctx, `SELECT `+fn+`(hashtextextended($1,0))`, "commercialgeo:"+tenant); e != nil {
		return e
	}
	_, e := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "registration-reward:"+tenant)
	return e
}
func (s *PolicyService) Ready(ctx context.Context) error {
	if ctx == nil {
		return ErrInvalid
	}
	for _, sql := range []string{
		`SELECT change_id,tenant_id,country,requested_by,approved_by,reason,fingerprint,policy_id,created_at FROM configuration.registration_reward_commands LIMIT 0`,
		`SELECT id,tenant_id,country,version,revision,change_id,eligible_created_from,snapshot,fingerprint,published_at FROM configuration.registration_reward_policies LIMIT 0`,
		`SELECT tenant_id,country,revision,policy_id,active,eligible_created_from FROM configuration.registration_reward_heads LIMIT 0`,
	} {
		rows, e := s.pool.Query(ctx, sql)
		if e != nil {
			return errors.Join(ErrUnavailable, e)
		}
		rows.Close()
		if e = rows.Err(); e != nil {
			return errors.Join(ErrUnavailable, e)
		}
	}
	var writable bool
	e := s.pool.QueryRow(ctx, `SELECT has_table_privilege(current_user,'configuration.registration_reward_commands','INSERT') AND has_table_privilege(current_user,'configuration.registration_reward_policies','INSERT') AND has_table_privilege(current_user,'configuration.registration_reward_heads','INSERT') AND has_column_privilege(current_user,'configuration.registration_reward_heads','revision','UPDATE') AND has_column_privilege(current_user,'configuration.registration_reward_heads','policy_id','UPDATE') AND has_column_privilege(current_user,'configuration.registration_reward_heads','active','UPDATE')`).Scan(&writable)
	if e != nil {
		return errors.Join(ErrUnavailable, e)
	}
	if !writable {
		return ErrUnavailable
	}
	return nil
}

func (s *PolicyService) Apply(ctx context.Context, a Authorization, action, target string, raw []byte) error {
	a.Reason = strings.TrimSpace(a.Reason)
	if ctx == nil || !validID(a.TenantID) || !validCountry(a.Country) || !validID(a.RequestedBy) || !validID(a.ApprovedBy) || a.RequestedBy == a.ApprovedBy || utf8.RuneCountInString(a.Reason) < 8 || utf8.RuneCountInString(a.Reason) > 500 || !regexp.MustCompile(`^[A-Za-z0-9._:-]{8,160}$`).MatchString(a.ChangeID) {
		return ErrForbidden
	}
	var in PolicyInput
	if action != PublishPolicy || !validID(target) || !decode(raw, &in) || !validPolicy(in) {
		return ErrInvalid
	}
	fp := hash(struct {
		Authorization  Authorization
		Action, Target string
		Input          PolicyInput
	}{a, action, target, in})
	tx, e := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if e != nil {
		return e
	}
	defer tx.Rollback(ctx)
	if e = scopeLock(ctx, tx, a.TenantID, true); e != nil {
		return e
	}
	var prior string
	e = tx.QueryRow(ctx, `SELECT fingerprint FROM configuration.registration_reward_commands WHERE change_id=$1`, a.ChangeID).Scan(&prior)
	if e == nil {
		if prior != fp {
			return ErrConflict
		}
		return nil
	}
	if !errors.Is(e, pgx.ErrNoRows) {
		return e
	}
	var revision int64
	var cutoff time.Time
	e = tx.QueryRow(ctx, `SELECT revision,eligible_created_from FROM configuration.registration_reward_heads WHERE tenant_id=$1 AND country=$2`, a.TenantID, a.Country).Scan(&revision, &cutoff)
	if e != nil && !errors.Is(e, pgx.ErrNoRows) {
		return e
	}
	if revision != in.ExpectedRevision {
		return ErrConflict
	}
	// Enrollment is observed by the identity owner using the database clock.
	// The publication boundary must use that same clock: a slightly ahead
	// application host must not exclude registrations committed after publish.
	// This read is after the authority lock, so an old application time cannot
	// backdate either the default cutoff or an explicitly supplied cutoff.
	var now time.Time
	if e = tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); e != nil {
		return e
	}
	now = now.UTC().Truncate(time.Microsecond)
	if revision == 0 {
		cutoff = in.EligibleCreatedFrom.UTC().Truncate(time.Microsecond)
		if in.EligibleCreatedFrom.IsZero() {
			cutoff = now
		}
		if cutoff.Before(now) {
			return ErrInvalid
		}
	} else if !in.EligibleCreatedFrom.IsZero() && !in.EligibleCreatedFrom.Equal(cutoff) {
		return ErrConflict
	}
	in.EligibleCreatedFrom = cutoff
	policy := Policy{PolicyInput: in, ID: target, Revision: revision + 1, ChangeID: a.ChangeID, PublishedAt: now}
	snapshot, _ := json.Marshal(policy)
	policyFP := hash(policy)
	_, e = tx.Exec(ctx, `INSERT INTO configuration.registration_reward_commands(change_id,tenant_id,country,requested_by,approved_by,reason,fingerprint,policy_id,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, a.ChangeID, a.TenantID, a.Country, a.RequestedBy, a.ApprovedBy, a.Reason, fp, target, now)
	if e != nil {
		return policyError(e)
	}
	_, e = tx.Exec(ctx, `INSERT INTO configuration.registration_reward_policies(id,tenant_id,country,version,revision,change_id,eligible_created_from,snapshot,fingerprint,published_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, target, a.TenantID, a.Country, in.Version, policy.Revision, a.ChangeID, cutoff, snapshot, policyFP, now)
	if e != nil {
		return policyError(e)
	}
	_, e = tx.Exec(ctx, `INSERT INTO configuration.registration_reward_heads(tenant_id,country,revision,policy_id,active,eligible_created_from) VALUES($1,$2,$3,$4,$5,$6) ON CONFLICT(tenant_id,country) DO UPDATE SET revision=EXCLUDED.revision,policy_id=EXCLUDED.policy_id,active=EXCLUDED.active`, a.TenantID, a.Country, policy.Revision, target, in.Active, cutoff)
	if e != nil {
		return policyError(e)
	}
	return policyError(tx.Commit(ctx))
}
func policyError(e error) error {
	var p *pgconn.PgError
	if errors.As(e, &p) && (p.Code == "23505" || p.Code == "40001" || p.Code == "40P01") {
		return errors.Join(ErrConflict, e)
	}
	return e
}
func (s *PolicyService) Workspace(ctx context.Context, tenant, country string) (Workspace, error) {
	v := Workspace{Country: country, SnapshotAt: s.clock().UTC()}
	if ctx == nil || !validID(tenant) || !validCountry(country) {
		return v, ErrInvalid
	}
	p, _, e := currentPolicySnapshot(ctx, s.pool, wallet.Scope{TenantID: tenant, Country: country})
	if errors.Is(e, pgx.ErrNoRows) {
		return v, nil
	}
	if e != nil {
		return v, e
	}
	v.Policy = &p
	v.Configured = p.Active
	return v, nil
}
