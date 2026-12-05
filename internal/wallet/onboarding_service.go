package wallet

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/financial"
)

type OnboardingService struct {
	pool      *pgxpool.Pool
	clock     func() time.Time
	authority OnboardingAuthority
	points    *PostgresService
}

func NewOnboardingService(pool *pgxpool.Pool, clock func() time.Time, authority OnboardingAuthority) (*OnboardingService, error) {
	if pool == nil || clock == nil || authority == nil {
		return nil, ErrInvalidRequest
	}
	points, e := NewPostgresService(pool, clock, RewardPolicy{}, Program{})
	if e != nil {
		return nil, e
	}
	return &OnboardingService{pool, clock, authority, points}, nil
}
func (s *OnboardingService) Ready(ctx context.Context) error {
	if ctx == nil {
		return ErrInvalidRequest
	}
	var batch pgx.Batch
	for _, sql := range []string{
		`SELECT tenant_id,country,customer_identity_id,balance_points,updated_at FROM wallet.accounts LIMIT 0`,
		`SELECT id,tenant_id,country,customer_identity_id,entry_type,category,source_reference,idempotency_key,delta_points,balance_after,original_expiry_at,created_at FROM wallet.ledger_entries LIMIT 0`,
		`SELECT ledger_entry_id,remaining_points,expires_at FROM wallet.credit_lots LIMIT 0`,
		`SELECT tenant_id,country,claim_type,claim_reference,customer_identity_id,device_reference_hash,awarded_points,created_at FROM wallet.reward_claims LIMIT 0`,
		`SELECT tenant_id,country,customer_identity_id,referral_code,activated,purchase_reference,activated_at FROM wallet.referral_applications LIMIT 0`,
		`SELECT id,completion_id,tenant_id,customer_identity_id,country,policy_id,fingerprint,receipt,created_at FROM wallet.registration_reward_batches LIMIT 0`,
		`SELECT tenant_id,customer_identity_id,country,origin_kind,source_reference,created_at FROM wallet.registration_referral_guards LIMIT 0`,
		`SELECT tenant_id,customer_identity_id,country,completion_id,policy_id,outcome,private_device_hash,ledger_entry_id,created_at FROM wallet.registration_welcome_guards LIMIT 0`,
		`SELECT tenant_id,customer_identity_id,country,claim_kind,completion_id,private_device_hash,ledger_entry_id,peer_ledger_entry_id,created_at FROM wallet.registration_reward_claims LIMIT 0`,
		`SELECT id,tenant_id,identity_id,country,event_kind,session_id,authorized_terms,authority_seal,created_at FROM identity.registration_reward_completion_authority LIMIT 0`,
		`SELECT identity_id,tenant_id,created_at,disabled_at,is_customer,profile_complete,deletion_effective,registration_country,first_session_id,registered_at,enrollment_observed_at,authenticated_at FROM identity.registration_reward_subject_authority LIMIT 0`,
		`SELECT id,identity_id,tenant_id,country,device_reference,authenticated_at,refresh_expires_at,revoked_at FROM identity.registration_reward_session_authority LIMIT 0`,
		`SELECT evidence_id,identity_id,purpose,granted,policy_version,recorded_at,version FROM identity.registration_reward_consent_authority LIMIT 0`,
		`SELECT id,tenant_id,country,version,revision,change_id,eligible_created_from,snapshot,fingerprint,published_at FROM configuration.registration_reward_policies LIMIT 0`,
		`SELECT tenant_id,country,revision,policy_id,active,eligible_created_from FROM configuration.registration_reward_heads LIMIT 0`,
		`SELECT tenant_id,country,revision,document,published_at FROM configuration.snapshots LIMIT 0`,
	} {
		batch.Queue(sql)
	}
	var permitted bool
	batch.Queue(`SELECT has_table_privilege(current_user,'wallet.registration_reward_batches','INSERT') AND has_table_privilege(current_user,'wallet.registration_reward_claims','INSERT') AND has_table_privilege(current_user,'wallet.registration_welcome_guards','INSERT') AND has_table_privilege(current_user,'wallet.registration_referral_guards','INSERT') AND has_function_privilege(current_user,'identity.registration_reward_devices_distinct(text,text,text,text,text)','EXECUTE')`).
		QueryRow(func(row pgx.Row) error { return row.Scan(&permitted) })
	if err := s.pool.SendBatch(ctx, &batch).Close(); err != nil {
		return err
	}
	if !permitted {
		return ErrRewardNotEligible
	}
	return nil
}
func onboardingHash(v any) string {
	raw, _ := json.Marshal(v)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
func onboardingKey(id, kind string) string { return "registration-reward-" + id + "-" + kind }
func onboardingCategory(kind string) string {
	switch kind {
	case "welcome":
		return "WELCOME_REGISTRATION"
	case "sender":
		return "ONBOARDING_REFERRAL_SENDER"
	case "recipient":
		return "ONBOARDING_REFERRAL_RECIPIENT"
	}
	return ""
}

type onboardReader interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func onboardingEntry(ctx context.Context, q onboardReader, scope Scope, id string) (LedgerEntry, error) {
	return scanWalletEntry(q.QueryRow(ctx, `SELECT id::text,entry_type,category,source_reference,COALESCE(reverses_entry_id::text,''),delta_points,balance_after,original_expiry_at,created_at FROM wallet.ledger_entries WHERE id=$1 AND tenant_id=$2 AND country=$3 AND customer_identity_id=$4`, id, scope.TenantID, scope.Country, scope.CustomerID))
}
func sameOnboardingEntry(a, b LedgerEntry) bool {
	expiry := a.OriginalExpiryAt == nil && b.OriginalExpiryAt == nil || a.OriginalExpiryAt != nil && b.OriginalExpiryAt != nil && a.OriginalExpiryAt.Equal(*b.OriginalExpiryAt)
	return a.ID == b.ID && a.Type == b.Type && a.Category == b.Category && a.SourceReference == b.SourceReference && a.ReversesEntryID == b.ReversesEntryID && a.DeltaPoints == b.DeltaPoints && a.BalanceAfter == b.BalanceAfter && a.CreatedAt.Equal(b.CreatedAt) && expiry
}
func verifyOnboardingReceipt(ctx context.Context, q onboardReader, r OnboardingReceipt) error {
	if !postgresWalletScope(r.Scope) || (r.EventKind != "REGISTRATION" && r.EventKind != "ONBOARDING") || r.BatchID == "" || r.CompletionID == "" || r.PolicyID == "" || len(r.PolicyFingerprint) != 64 || r.Credits == nil {
		return ErrIdempotencyConflict
	}
	seen := map[string]bool{}
	kinds := map[string]OnboardingCredit{}
	for _, credit := range r.Credits {
		if _, duplicate := kinds[credit.Kind]; duplicate {
			return ErrIdempotencyConflict
		}
		kinds[credit.Kind] = credit
		if credit.Scope.TenantID != r.Scope.TenantID || credit.Scope.Country != r.Scope.Country || !postgresWalletScope(credit.Scope) || credit.CommandKey != onboardingKey(credit.SourceCompletionID, credit.Kind) || onboardingCategory(credit.Kind) == "" || seen[credit.Entry.ID] || credit.Entry.Type != EntryCredit || credit.Entry.Category != onboardingCategory(credit.Kind) || credit.Entry.SourceReference != "registration-"+credit.SourceCompletionID || credit.Entry.DeltaPoints < 1 || credit.Entry.DeltaPoints > financial.MaxSafeMinor || credit.Entry.OriginalExpiryAt == nil {
			return ErrIdempotencyConflict
		}
		if !credit.Existing && credit.SourceCompletionID != r.CompletionID {
			return ErrIdempotencyConflict
		}
		if credit.Kind != "sender" && credit.Scope.CustomerID != r.Scope.CustomerID {
			return ErrIdempotencyConflict
		}
		seen[credit.Entry.ID] = true
		actual, e := onboardingEntry(ctx, q, credit.Scope, credit.Entry.ID)
		if e != nil {
			return e
		}
		if !sameOnboardingEntry(actual, credit.Entry) {
			return ErrIdempotencyConflict
		}
		var matched bool
		e = q.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM wallet.ledger_entries WHERE id=$1 AND tenant_id=$2 AND country=$3 AND customer_identity_id=$4 AND idempotency_key=$5)`, credit.Entry.ID, credit.Scope.TenantID, credit.Scope.Country, credit.Scope.CustomerID, credit.CommandKey).Scan(&matched)
		if e != nil {
			return e
		}
		if !matched {
			return ErrIdempotencyConflict
		}
	}

	welcome, hasWelcome := kinds["welcome"]
	if (r.WelcomeState == "AWARDED" || r.WelcomeState == "ALREADY_AWARDED") != hasWelcome {
		return ErrIdempotencyConflict
	}
	if hasWelcome {
		var valid bool
		e := q.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM wallet.registration_welcome_guards g JOIN wallet.registration_reward_claims c USING(tenant_id,customer_identity_id,country,completion_id) WHERE g.tenant_id=$1 AND g.customer_identity_id=$2 AND g.country=$3 AND g.completion_id=$4 AND g.outcome='AWARDED' AND g.ledger_entry_id=$5 AND c.claim_kind='WELCOME' AND c.ledger_entry_id=g.ledger_entry_id AND c.private_device_hash=g.private_device_hash)`, r.Scope.TenantID, r.Scope.CustomerID, r.Scope.Country, welcome.SourceCompletionID, welcome.Entry.ID).Scan(&valid)
		if e != nil {
			return e
		}
		if !valid {
			return ErrIdempotencyConflict
		}
	}
	sender, hasSender := kinds["sender"]
	recipient, hasRecipient := kinds["recipient"]
	if hasSender != hasRecipient || (r.ReferralState == "AWARDED") != hasSender || r.EventKind == "REGISTRATION" && hasSender {
		return ErrIdempotencyConflict
	}
	if hasSender {
		if sender.Scope.CustomerID == r.Scope.CustomerID || sender.Existing || recipient.Existing {
			return ErrIdempotencyConflict
		}
		var valid bool
		e := q.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM wallet.registration_reward_claims c JOIN wallet.registration_referral_guards g USING(tenant_id,customer_identity_id,country) WHERE c.tenant_id=$1 AND c.customer_identity_id=$2 AND c.country=$3 AND c.claim_kind='REFERRAL' AND c.completion_id=$4 AND c.ledger_entry_id=$5 AND c.peer_ledger_entry_id=$6 AND g.origin_kind='ONBOARDING' AND g.source_reference=$7)`, r.Scope.TenantID, r.Scope.CustomerID, r.Scope.Country, r.CompletionID, recipient.Entry.ID, sender.Entry.ID, "onboarding-"+r.CompletionID).Scan(&valid)
		if e != nil {
			return e
		}
		if !valid {
			return ErrIdempotencyConflict
		}
	}
	return nil
}
func loadOnboardingReceipt(ctx context.Context, q onboardReader, id string) (OnboardingReceipt, bool, error) {
	var r OnboardingReceipt
	var raw []byte
	var fingerprint, batch, tenant, country, customer, policy string
	e := q.QueryRow(ctx, `SELECT receipt,fingerprint,id::text,tenant_id::text,country,customer_identity_id::text,policy_id::text FROM wallet.registration_reward_batches WHERE completion_id=$1`, id).Scan(&raw, &fingerprint, &batch, &tenant, &country, &customer, &policy)
	if errors.Is(e, pgx.ErrNoRows) {
		return r, false, nil
	}
	if e != nil {
		return r, false, e
	}
	if json.Unmarshal(raw, &r) != nil || r.CompletionID != id || r.BatchID != batch || r.Scope != (Scope{TenantID: tenant, Country: country, CustomerID: customer}) || r.PolicyID != policy || onboardingHash(r) != fingerprint {
		return r, false, ErrIdempotencyConflict
	}
	if e = verifyOnboardingReceipt(ctx, q, r); e != nil {
		return r, false, e
	}
	return r, true, nil
}
func (s *OnboardingService) FindOnboardingReward(ctx context.Context, id string) (OnboardingReceipt, bool, error) {
	if ctx == nil {
		return OnboardingReceipt{}, false, ErrInvalidRequest
	}
	if u, e := uuid.Parse(id); e != nil || u == uuid.Nil || u.String() != id {
		return OnboardingReceipt{}, false, ErrInvalidRequest
	}
	return loadOnboardingReceipt(ctx, s.pool, id)
}
func (s *OnboardingService) FindCreditByCommand(ctx context.Context, scope Scope, key string) (LedgerEntry, bool, error) {
	return s.points.FindCreditByCommand(ctx, scope, key)
}
func validOnboardingGrant(g OnboardingGrant) bool {
	if !postgresWalletScope(g.Scope) || (g.EventKind != "REGISTRATION" && g.EventKind != "ONBOARDING") || g.OccurredAt.IsZero() || !regexp.MustCompile(`^[a-f0-9]{64}$`).MatchString(g.PrivateDeviceHash) || !regexp.MustCompile(`^[a-f0-9]{64}$`).MatchString(g.PolicyFingerprint) {
		return false
	}
	if u, e := uuid.Parse(g.PolicyID); e != nil || u == uuid.Nil || u.String() != g.PolicyID {
		return false
	}
	for _, points := range []int64{g.WelcomePoints, g.ReferralSenderPoints, g.ReferralRecipientPoints} {
		if points < 0 || points > financial.MaxSafeMinor {
			return false
		}
	}
	expiry := func(points int64, at time.Time) bool {
		return points == 0 || at.After(g.OccurredAt) && !at.After(g.OccurredAt.Add(3*365*24*time.Hour))
	}
	if !expiry(g.WelcomePoints, g.WelcomeExpiresAt) || !expiry(g.ReferralRecipientPoints, g.ReferralExpiresAt) || g.WelcomePoints > 0 && (g.WelcomeDeviceAccountLimit < 1 || g.WelcomeDeviceAccountLimit > 100) {
		return false
	}
	if g.Referrer != nil {
		return g.EventKind == "ONBOARDING" && postgresWalletScope(*g.Referrer) && g.Referrer.TenantID == g.Scope.TenantID && g.Referrer.Country == g.Scope.Country && g.Referrer.CustomerID != g.Scope.CustomerID && g.ReferralSenderPoints > 0 && g.ReferralRecipientPoints > 0
	}
	return g.ReferralSenderPoints == 0 && g.ReferralRecipientPoints == 0
}
func (s *OnboardingService) AwardOnboardingReward(ctx context.Context, id string) (OnboardingReceipt, bool, error) {
	if ctx == nil {
		return OnboardingReceipt{}, false, ErrInvalidRequest
	}
	if u, e := uuid.Parse(id); e != nil || u == uuid.Nil || u.String() != id {
		return OnboardingReceipt{}, false, ErrInvalidRequest
	}
	tx, e := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if e != nil {
		return OnboardingReceipt{}, false, e
	}
	defer tx.Rollback(ctx)
	if r, found, e := loadOnboardingReceipt(ctx, tx, id); e != nil {
		return r, false, e
	} else if found {
		return r, true, tx.Commit(ctx)
	}
	g, e := s.authority(ctx, tx, id)
	if e != nil {
		return OnboardingReceipt{}, false, e
	}
	if g.CompletionID != id || !validOnboardingGrant(g) {
		return OnboardingReceipt{}, false, ErrRewardNotEligible
	}
	// The callback may hold these same locks while validating source facts.
	// Reacquisition also keeps custom authorities from bypassing global caps.
	for _, lock := range []struct{ fn, key string }{{"pg_advisory_xact_lock_shared", "commercialgeo:" + g.Scope.TenantID}, {"pg_advisory_xact_lock", "registration-reward:" + g.Scope.TenantID}} {
		if _, e = tx.Exec(ctx, `SELECT `+lock.fn+`(hashtextextended($1,0))`, lock.key); e != nil {
			return OnboardingReceipt{}, false, e
		}
	}
	if r, found, e := loadOnboardingReceipt(ctx, tx, id); e != nil {
		return r, false, e
	} else if found {
		if r.Scope != g.Scope || r.PolicyID != g.PolicyID || r.PolicyFingerprint != g.PolicyFingerprint {
			return r, false, ErrIdempotencyConflict
		}
		return r, true, tx.Commit(ctx)
	}
	now := s.clock().UTC().Truncate(time.Microsecond)
	var dbNow time.Time
	if e = tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&dbNow); e != nil {
		return OnboardingReceipt{}, false, e
	}
	if dbNow.After(now) {
		now = dbNow.UTC().Truncate(time.Microsecond)
	}
	r := OnboardingReceipt{BatchID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("registration-reward-batch:"+id)).String(), CompletionID: id, Scope: g.Scope, EventKind: g.EventKind, PolicyID: g.PolicyID, PolicyFingerprint: g.PolicyFingerprint, WelcomeState: "DISABLED", ReferralState: "NO_REFERRAL", Credits: []OnboardingCredit{}, CreatedAt: now}
	type award struct {
		kind   string
		scope  Scope
		points int64
		expiry time.Time
	}
	awards := []award{}
	var welcomeState, welcomeCountry, welcomeSource, welcomeID string
	e = tx.QueryRow(ctx, `SELECT outcome,country,completion_id::text,COALESCE(ledger_entry_id::text,'') FROM wallet.registration_welcome_guards WHERE tenant_id=$1 AND customer_identity_id=$2`, g.Scope.TenantID, g.Scope.CustomerID).Scan(&welcomeState, &welcomeCountry, &welcomeSource, &welcomeID)
	newWelcome := errors.Is(e, pgx.ErrNoRows)
	if e != nil && !newWelcome {
		return r, false, e
	}
	if !newWelcome {
		r.WelcomeState = welcomeState
		if welcomeState == "AWARDED" {
			scope := g.Scope
			scope.Country = welcomeCountry
			entry, e := onboardingEntry(ctx, tx, scope, welcomeID)
			if e != nil {
				return r, false, e
			}
			r.Credits = append(r.Credits, OnboardingCredit{Kind: "welcome", Scope: scope, CommandKey: onboardingKey(welcomeSource, "welcome"), SourceCompletionID: welcomeSource, Existing: true, Entry: entry})
			r.WelcomeState = "ALREADY_AWARDED"
		}
	} else if g.WelcomePoints > 0 {
		var count int64
		if e = tx.QueryRow(ctx, `SELECT count(*) FROM wallet.registration_reward_claims WHERE tenant_id=$1 AND claim_kind='WELCOME' AND private_device_hash=$2`, g.Scope.TenantID, g.PrivateDeviceHash).Scan(&count); e != nil {
			return r, false, e
		}
		if count >= g.WelcomeDeviceAccountLimit {
			r.WelcomeState = "DEVICE_LIMIT"
		} else {
			r.WelcomeState = "AWARDED"
			awards = append(awards, award{"welcome", g.Scope, g.WelcomePoints, g.WelcomeExpiresAt})
		}
	}
	newReferral := false
	if g.EventKind == "ONBOARDING" && g.Referrer != nil {
		var activated bool
		if e = tx.QueryRow(ctx, `SELECT activated FROM wallet.referral_applications WHERE tenant_id=$1 AND country=$2 AND customer_identity_id=$3 FOR UPDATE`, g.Scope.TenantID, g.Scope.Country, g.Scope.CustomerID).Scan(&activated); e != nil {
			return r, false, e
		}
		var origin, reference, guardCountry string
		e = tx.QueryRow(ctx, `SELECT origin_kind,source_reference,country FROM wallet.registration_referral_guards WHERE tenant_id=$1 AND customer_identity_id=$2`, g.Scope.TenantID, g.Scope.CustomerID).Scan(&origin, &reference, &guardCountry)
		if e == nil || activated {
			r.ReferralState = "LEGACY_ALREADY_AWARDED"
			if e == nil && origin == "ONBOARDING" {
				r.ReferralState = "ALREADY_AWARDED"
			}
		} else if !errors.Is(e, pgx.ErrNoRows) {
			return r, false, e
		} else {
			reference = "onboarding-" + id
			if _, e = tx.Exec(ctx, `INSERT INTO wallet.registration_referral_guards(tenant_id,customer_identity_id,country,origin_kind,source_reference,created_at) VALUES($1,$2,$3,'ONBOARDING',$4,$5)`, g.Scope.TenantID, g.Scope.CustomerID, g.Scope.Country, reference, now); e != nil {
				return r, false, e
			}
			newReferral = true
			r.ReferralState = "AWARDED"
			awards = append(awards, award{"sender", *g.Referrer, g.ReferralSenderPoints, g.ReferralExpiresAt}, award{"recipient", g.Scope, g.ReferralRecipientPoints, g.ReferralExpiresAt})
		}
	}
	owners := map[string]Scope{}
	for _, a := range awards {
		owners[scopeKey(a.scope)] = a.scope
	}
	scopes := make([]Scope, 0, len(owners))
	for _, scope := range owners {
		scopes = append(scopes, scope)
	}
	sort.Slice(scopes, func(i, j int) bool { return scopeKey(scopes[i]) < scopeKey(scopes[j]) })
	balances := map[string]int64{}
	for _, scope := range scopes {
		balance, e := lockWalletAccount(ctx, tx, scope, now)
		if e != nil {
			return r, false, e
		}
		balances[scopeKey(scope)] = balance
	}
	// Account acquisition may block past an original reward expiry. Refresh
	// only the processing clock after ALL account locks; original award terms
	// and expiry never move with lock waits or recovery.
	if e = tx.QueryRow(ctx, `SELECT GREATEST($1::timestamptz,clock_timestamp())`, s.clock().UTC()).Scan(&now); e != nil {
		return r, false, e
	}
	now = now.UTC().Truncate(time.Microsecond)
	r.CreatedAt = now
	for _, scope := range scopes {
		_, balance, err := s.points.expireLocked(ctx, tx, scope, balances[scopeKey(scope)], now)
		if err != nil {
			return r, false, err
		}
		balances[scopeKey(scope)] = balance
	}
	newEntries := map[string]LedgerEntry{}
	for _, a := range awards {
		balance := balances[scopeKey(a.scope)]
		if balance < 0 || balance > financial.MaxSafeMinor || a.points > financial.MaxSafeMinor-balance {
			return r, false, ErrRewardNotEligible
		}
		key := onboardingKey(id, a.kind)
		fingerprint := onboardingHash(struct {
			ID, Kind, Policy string
			Scope            Scope
			Points           int64
			Expiry           time.Time
		}{id, a.kind, g.PolicyFingerprint, a.scope, a.points, a.expiry})
		entry, next, e := appendWalletEntry(ctx, tx, a.scope, key, fingerprint, EntryCredit, onboardingCategory(a.kind), "registration-"+id, "", a.points, balance, &a.expiry, now)
		if e != nil {
			return r, false, e
		}
		balances[scopeKey(a.scope)] = next
		if _, e = tx.Exec(ctx, `INSERT INTO wallet.credit_lots(ledger_entry_id,remaining_points,expires_at) VALUES($1,$2,$3)`, entry.ID, a.points, a.expiry); e != nil {
			return r, false, e
		}
		claimType := "ONBOARDING_REFERRAL"
		if a.kind == "welcome" {
			claimType = "WELCOME"
		}
		if _, e = tx.Exec(ctx, `INSERT INTO wallet.reward_claims(tenant_id,country,claim_type,claim_reference,customer_identity_id,device_reference_hash,awarded_points,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, a.scope.TenantID, a.scope.Country, claimType, id+":"+a.scope.CustomerID, a.scope.CustomerID, g.PrivateDeviceHash, a.points, now); e != nil {
			return r, false, e
		}
		r.Credits = append(r.Credits, OnboardingCredit{Kind: a.kind, Scope: a.scope, CommandKey: key, SourceCompletionID: id, Entry: entry})
		newEntries[a.kind] = entry
	}
	if newWelcome {
		var entryID any
		if entry, ok := newEntries["welcome"]; ok {
			entryID = entry.ID
			if _, e = tx.Exec(ctx, `INSERT INTO wallet.registration_reward_claims(tenant_id,customer_identity_id,country,claim_kind,completion_id,private_device_hash,ledger_entry_id,created_at) VALUES($1,$2,$3,'WELCOME',$4,$5,$6,$7)`, g.Scope.TenantID, g.Scope.CustomerID, g.Scope.Country, id, g.PrivateDeviceHash, entry.ID, now); e != nil {
				return r, false, e
			}
		}
		if _, e = tx.Exec(ctx, `INSERT INTO wallet.registration_welcome_guards(tenant_id,customer_identity_id,country,completion_id,policy_id,outcome,private_device_hash,ledger_entry_id,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, g.Scope.TenantID, g.Scope.CustomerID, g.Scope.Country, id, g.PolicyID, r.WelcomeState, g.PrivateDeviceHash, entryID, now); e != nil {
			return r, false, e
		}
	}
	if newReferral {
		recipient, sender := newEntries["recipient"], newEntries["sender"]
		if _, e = tx.Exec(ctx, `INSERT INTO wallet.registration_reward_claims(tenant_id,customer_identity_id,country,claim_kind,completion_id,private_device_hash,ledger_entry_id,peer_ledger_entry_id,created_at) VALUES($1,$2,$3,'REFERRAL',$4,$5,$6,$7,$8)`, g.Scope.TenantID, g.Scope.CustomerID, g.Scope.Country, id, g.PrivateDeviceHash, recipient.ID, sender.ID, now); e != nil {
			return r, false, e
		}
		if _, e = tx.Exec(ctx, `UPDATE wallet.referral_applications SET activated=true,purchase_reference=$4,activated_at=$5 WHERE tenant_id=$1 AND country=$2 AND customer_identity_id=$3 AND NOT activated`, g.Scope.TenantID, g.Scope.Country, g.Scope.CustomerID, "onboarding-"+id, now); e != nil {
			return r, false, e
		}
	}
	// SQL/claim work can also cross a very short original lifetime. The final
	// sweep uses a fresh database-fenced clock before making a balance visible.
	if e = tx.QueryRow(ctx, `SELECT GREATEST($1::timestamptz,clock_timestamp())`, s.clock().UTC()).Scan(&now); e != nil {
		return r, false, e
	}
	now = now.UTC().Truncate(time.Microsecond)
	for _, scope := range scopes {
		balance := balances[scopeKey(scope)]
		_, balance, e = s.points.expireLocked(ctx, tx, scope, balance, now)
		if e != nil {
			return r, false, e
		}
		if e = updateWalletAccount(ctx, tx, scope, balance, now); e != nil {
			return r, false, e
		}
	}
	raw, _ := json.Marshal(r)
	if _, e = tx.Exec(ctx, `INSERT INTO wallet.registration_reward_batches(id,completion_id,tenant_id,customer_identity_id,country,policy_id,fingerprint,receipt,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, r.BatchID, id, g.Scope.TenantID, g.Scope.CustomerID, g.Scope.Country, g.PolicyID, onboardingHash(r), raw, now); e != nil {
		return r, false, e
	}
	if e = verifyOnboardingReceipt(ctx, tx, r); e != nil {
		return r, false, e
	}
	if e = tx.Commit(ctx); e != nil {
		return r, false, fmt.Errorf("commit registration reward batch: %w", e)
	}
	return r, false, nil
}
