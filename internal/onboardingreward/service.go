package onboardingreward

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/identity"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

type Wallet interface {
	Ready(context.Context) error
	AwardOnboardingReward(context.Context, string) (wallet.OnboardingReceipt, bool, error)
	FindOnboardingReward(context.Context, string) (wallet.OnboardingReceipt, bool, error)
	FindCreditByCommand(context.Context, wallet.Scope, string) (wallet.LedgerEntry, bool, error)
}
type Service struct {
	pool   *pgxpool.Pool
	clock  func() time.Time
	wallet Wallet
	keys   rewardKeys
}

func NewService(pool *pgxpool.Pool, clock func() time.Time, w Wallet, options Keys) (*Service, error) {
	if pool == nil || clock == nil || w == nil {
		return nil, ErrInvalid
	}
	keys, e := loadKeys(options)
	if e != nil {
		return nil, e
	}
	return &Service{pool, clock, w, keys}, nil
}
func (s *Service) Ready(ctx context.Context) error {
	if ctx == nil {
		return ErrInvalid
	}
	var batch pgx.Batch
	for _, sql := range []string{
		`SELECT id,tenant_id,identity_id,country,event_kind,session_id,authorized_terms,authority_seal,state,progress,next_attempt_at,lease_token,lease_until,attempts,created_at,updated_at FROM identity.registration_reward_completions LIMIT 0`,
		`SELECT tenant_id,identity_id,country,first_session_id,registered_at,enrollment_observed_at,authenticated_at FROM identity.registration_reward_registrations LIMIT 0`,
		`SELECT identity_id,tenant_id,created_at,disabled_at,is_customer,profile_complete,deletion_effective,registration_country,first_session_id,registered_at,enrollment_observed_at,authenticated_at FROM identity.registration_reward_subject_authority LIMIT 0`,
		`SELECT id,identity_id,tenant_id,country,device_reference,authenticated_at,refresh_expires_at,revoked_at FROM identity.registration_reward_session_authority LIMIT 0`,
		`SELECT evidence_id,identity_id,purpose,granted,policy_version,recorded_at,version FROM identity.registration_reward_consent_authority LIMIT 0`,
		`SELECT tenant_id,country,customer_identity_id,referral_code,applied_at,activated,referrer_identity_id,referrer_tenant_id,referrer_country FROM wallet.registration_referral_attribution LIMIT 0`,
		`SELECT snapshot,fingerprint,eligible_created_from FROM configuration.registration_reward_policies LIMIT 0`,
		`SELECT tenant_id,country,revision,policy_id,active,eligible_created_from FROM configuration.registration_reward_heads LIMIT 0`,
		`SELECT tenant_id,country,revision,document,published_at FROM configuration.snapshots LIMIT 0`,
	} {
		batch.Queue(sql)
	}
	var allowed bool
	batch.Queue(`SELECT has_table_privilege(current_user,'identity.registration_reward_completions','INSERT') AND has_column_privilege(current_user,'identity.registration_reward_completions','state','UPDATE') AND has_column_privilege(current_user,'identity.registration_reward_completions','progress','UPDATE') AND has_column_privilege(current_user,'identity.registration_reward_completions','lease_token','UPDATE') AND has_column_privilege(current_user,'identity.registration_reward_completions','lease_until','UPDATE') AND has_column_privilege(current_user,'identity.registration_reward_completions','next_attempt_at','UPDATE')`).
		QueryRow(func(row pgx.Row) error { return row.Scan(&allowed) })
	if err := s.pool.SendBatch(ctx, &batch).Close(); err != nil {
		return errors.Join(ErrUnavailable, err)
	}
	if !allowed {
		return ErrUnavailable
	}
	return s.wallet.Ready(ctx)
}
func scopeFor(t identity.TrustedIdentity) (wallet.Scope, error) {
	if !validID(t.TenantID) || !validID(t.Subject) || !validCountry(t.Country) || t.Session == "" || len(t.Session) > 128 {
		return wallet.Scope{}, ErrForbidden
	}
	return wallet.Scope{TenantID: t.TenantID, Country: t.Country, CustomerID: t.Subject}, nil
}
func liveActor(ctx context.Context, q rowReader, t identity.TrustedIdentity, now time.Time) (wallet.Scope, subjectFact, sessionFact, error) {
	scope, e := scopeFor(t)
	if e != nil {
		return scope, subjectFact{}, sessionFact{}, e
	}
	subj, e := subject(ctx, q, scope)
	if e != nil {
		return scope, subj, sessionFact{}, e
	}
	sess, e := session(ctx, q, scope, t.Session)
	if e != nil {
		return scope, subj, sess, e
	}
	if subj.disabled != nil || subj.deletion || !subj.customer || sess.revoked != nil || !now.Before(sess.expiry) || sess.auth.After(now) {
		return scope, subj, sess, ErrForbidden
	}
	return scope, subj, sess, nil
}

type record struct {
	id                 string
	scope              wallet.Scope
	kind, state, token string
	raw                []byte
	seal               string
	attempts           int
}

func scanRecord(row pgx.Row) (record, bool, error) {
	var v record
	e := row.Scan(&v.id, &v.scope.TenantID, &v.scope.Country, &v.scope.CustomerID, &v.kind, &v.state, &v.raw, &v.seal, &v.token, &v.attempts)
	if errors.Is(e, pgx.ErrNoRows) {
		return v, false, nil
	}
	return v, e == nil, e
}

const recordSelect = `SELECT id::text,tenant_id,country,identity_id,event_kind,state,authorized_terms,authority_seal,COALESCE(lease_token::text,''),attempts FROM identity.registration_reward_completions`

func (s *Service) authorize(ctx context.Context, trusted identity.TrustedIdentity, kind string) (record, error) {
	scope, e := scopeFor(trusted)
	if e != nil {
		return record{}, e
	}
	if kind != Registration && kind != Onboarding {
		return record{}, ErrInvalid
	}
	tx, e := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if e != nil {
		return record{}, e
	}
	defer tx.Rollback(ctx)
	if e = scopeLock(ctx, tx, scope.TenantID, false); e != nil {
		return record{}, e
	}
	var now time.Time
	if e = tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); e != nil {
		return record{}, e
	}
	now = now.UTC().Truncate(time.Microsecond)
	_, _, sess, e := liveActor(ctx, tx, trusted, now)
	if e != nil {
		return record{}, e
	}
	if previous, found, e := scanRecord(tx.QueryRow(ctx, recordSelect+` WHERE tenant_id=$1 AND identity_id=$2 AND event_kind=$3`, scope.TenantID, scope.CustomerID, kind)); e != nil {
		return record{}, e
	} else if found {
		return previous, tx.Commit(ctx)
	}
	if e = ensureRegistration(ctx, tx, scope); e != nil {
		return record{}, e
	}
	subj, e := subject(ctx, tx, scope)
	if e != nil {
		return record{}, e
	}
	p, fp, e := currentPolicy(ctx, tx, scope)
	if e != nil {
		return record{}, e
	}
	if subj.country != scope.Country || subj.registered == nil || !subj.registered.Equal(subj.created) || (subj.enrolled == nil || subj.enrolled.Before(p.EligibleCreatedFrom) || subj.enrolled.After(now)) || subj.created.After(now) || kind == Onboarding && !subj.profile {
		return record{}, ErrIneligible
	}
	consents, e := currentConsentEvidence(ctx, tx, scope, now)
	if e != nil {
		return record{}, e
	}
	first, e := session(ctx, tx, scope, subj.firstSession)
	if e != nil {
		return record{}, e
	}
	var rawDevice string
	e = tx.QueryRow(ctx, `SELECT device_id FROM identity.sessions WHERE id=$1 AND tenant_id=$2 AND identity_id=$3 AND country=$4`, subj.firstSession, scope.TenantID, scope.CustomerID, scope.Country).Scan(&rawDevice)
	if e != nil {
		return record{}, e
	}
	if rawDevice == "" {
		return record{}, ErrIneligible
	}
	id := uuid.NewSHA1(uuid.NameSpaceOID, []byte("registration-reward:"+scope.TenantID+":"+scope.CustomerID+":"+kind)).String()
	terms := completionTerms{Version: "registration-reward-v1", ID: id, Scope: scope, EventKind: kind, SessionID: trusted.Session, SessionAuthenticatedAt: sess.auth, SessionExpiresAt: sess.expiry, SessionDeviceDigest: digest(sess.device), RegistrationSessionID: subj.firstSession, RegistrationDeviceDigest: digest(first.device), PrivateDeviceHash: s.keys.deviceHash(scope.TenantID, rawDevice), SigningKeyID: s.keys.current, RegisteredAt: subj.created, EnrollmentObservedAt: *subj.enrolled, OccurredAt: now, Policy: p, PolicyFingerprint: fp, Consents: consents}
	if kind == Onboarding && p.ReferralSenderPoints > 0 {
		var peer wallet.Scope
		var code string
		var applied time.Time
		e = tx.QueryRow(ctx, `SELECT referrer_tenant_id::text,referrer_country,referrer_identity_id::text,referral_code,applied_at FROM wallet.registration_referral_attribution WHERE tenant_id=$1 AND country=$2 AND customer_identity_id=$3`, scope.TenantID, scope.Country, scope.CustomerID).Scan(&peer.TenantID, &peer.Country, &peer.CustomerID, &code, &applied)
		if e != nil && !errors.Is(e, pgx.ErrNoRows) {
			return record{}, e
		}
		if e == nil {
			if peer.TenantID != scope.TenantID || peer.Country != scope.Country || peer.CustomerID == scope.CustomerID || !validID(peer.CustomerID) || applied.After(now) {
				return record{}, ErrIneligible
			}
			terms.Referrer = &peer
			terms.ReferralCode = code
			terms.ReferralAppliedAt = &applied
		}
	}
	raw, _ := json.Marshal(terms)
	seal := s.keys.seal(terms)
	_, e = tx.Exec(ctx, `INSERT INTO identity.registration_reward_completions(id,tenant_id,identity_id,country,event_kind,session_id,authorized_terms,authority_seal,next_attempt_at,created_at,updated_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$9,$9)`, id, scope.TenantID, scope.CustomerID, scope.Country, kind, trusted.Session, raw, seal, now)
	if e != nil {
		return record{}, e
	}
	if e = tx.Commit(ctx); e != nil {
		return record{}, e
	}
	return record{id: id, scope: scope, kind: kind, state: "AUTHORIZED", raw: raw, seal: seal}, nil
}
func (s *Service) Register(ctx context.Context, trusted identity.TrustedIdentity) (View, error) {
	return s.complete(ctx, trusted, Registration)
}
func (s *Service) CompleteOnboarding(ctx context.Context, trusted identity.TrustedIdentity) (View, error) {
	return s.complete(ctx, trusted, Onboarding)
}
func (s *Service) complete(ctx context.Context, trusted identity.TrustedIdentity, kind string) (View, error) {
	if ctx == nil {
		return View{}, ErrInvalid
	}
	bounded, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	row, e := s.authorize(bounded, trusted, kind)
	if errors.Is(e, ErrDisabled) {
		return View{EventKind: kind, State: "NOT_CONFIGURED"}, nil
	}
	if e != nil {
		return View{}, e
	}
	// A durable receipt remains authoritative even after identity acknowledgement
	// or policy dependencies change; it must not be reported pending on replay.
	if receipt, found, lookupErr := s.wallet.FindOnboardingReward(bounded, row.id); lookupErr != nil {
		return View{}, lookupErr
	} else if found {
		if receipt.Scope != row.scope || receipt.EventKind != row.kind {
			return View{}, ErrConflict
		}
		return receiptView(receipt), nil
	}
	claimed, found, e := s.claim(bounded, row.id)
	if e != nil {
		return View{}, e
	}
	if !found {
		return View{CompletionID: row.id, EventKind: kind, State: "PENDING"}, nil
	}
	receipt, e := s.process(bounded, claimed)
	if e != nil {
		if release := s.release(bounded, claimed); release != nil {
			return View{CompletionID: row.id, EventKind: kind, State: "PENDING"}, errors.Join(ErrPending, e, release)
		}
		return View{CompletionID: row.id, EventKind: kind, State: "PENDING"}, errors.Join(ErrPending, e)
	}
	return receiptView(receipt), nil
}
func receiptView(r wallet.OnboardingReceipt) View {
	v := View{CompletionID: r.CompletionID, EventKind: r.EventKind, State: "SETTLED", WelcomeState: r.WelcomeState, ReferralState: r.ReferralState}
	for _, c := range r.Credits {
		if c.Scope.CustomerID != r.Scope.CustomerID {
			continue
		}
		if c.Kind == "welcome" {
			v.WelcomePoints = c.Entry.DeltaPoints
			v.WelcomeExpiresAt = c.Entry.OriginalExpiryAt
		}
		if c.Kind == "recipient" {
			v.ReferralPoints = c.Entry.DeltaPoints
			v.ReferralExpiresAt = c.Entry.OriginalExpiryAt
		}
	}
	return v
}
