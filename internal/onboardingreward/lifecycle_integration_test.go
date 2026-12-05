//go:build integration

package onboardingreward

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/identity"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

type localVerifier struct{}

func (localVerifier) Verify(_ context.Context, provider, token string) (identity.ProviderIdentity, error) {
	return identity.ProviderIdentity{Provider: provider, Subject: token}, nil
}

type rewardFixture struct {
	ctx                            context.Context
	root, identityPool, walletPool *pgxpool.Pool
	tenant                         string
	identity                       *identity.Service
	policy                         *PolicyService
	points                         *wallet.PostgresService
	awards                         *wallet.OnboardingService
	service                        *Service
	keys                           Keys
	input                          PolicyInput
}

func newRewardFixture(t *testing.T, ctx context.Context, root *pgxpool.Pool) *rewardFixture {
	t.Helper()
	f := &rewardFixture{ctx: ctx, root: root, tenant: uuid.NewString()}
	f.identityPool = rewardRuntime(t, ctx, root, "planext4u_identity_runtime")
	f.walletPool = rewardRuntime(t, ctx, root, "planext4u_wallet_runtime")
	admin := rewardRuntime(t, ctx, root, "planext4u_admin_runtime")
	f.policy, _ = NewPolicyService(admin, time.Now)
	private, e := rsa.GenerateKey(rand.Reader, 2048)
	if e != nil {
		t.Fatal(e)
	}
	issuer, e := identity.NewJWTIssuer(identity.JWTIssuerConfig{Issuer: "https://synthetic.invalid", Audience: "local-reward-gate", KeyID: "synthetic", Key: private, AccessTTL: 5 * time.Minute, Now: time.Now})
	if e != nil {
		t.Fatal(e)
	}
	hasher, e := identity.NewHMACRefreshHasher([]byte("synthetic-private-refresh-hash-key-0123456789"))
	if e != nil {
		t.Fatal(e)
	}
	repo, _ := identity.NewPostgresRepository(f.identityPool)
	f.identity, e = identity.NewService(identity.ServiceConfig{TenantID: f.tenant, AllowedCountries: []string{"IN", "NG"}, SessionTTL: 30 * 24 * time.Hour, Repository: repo, ProviderVerifier: localVerifier{}, TokenIssuer: issuer, RefreshFactory: identity.RandomRefreshTokenFactory{}, RefreshHasher: hasher, Now: time.Now})
	if e != nil {
		t.Fatal(e)
	}
	identityPolicy, _ := NewPolicyService(f.identityPool, time.Now)
	f.identity.SetRequiredConsentValidator(identityPolicy.ValidateRequiredConsent)
	f.points, e = wallet.NewPostgresService(f.walletPool, time.Now, wallet.RewardPolicy{ReferralSenderPoints: 7, ReferralRecipientPoints: 9, ReferralExpiry: 24 * time.Hour}, wallet.Program{ReferralBaseURL: "https://synthetic.invalid/ref"})
	if e != nil {
		t.Fatal(e)
	}
	f.points.SetRegistrationReferralGuard(ReferralGuard())
	deviceKey, signingKey := make([]byte, 32), make([]byte, 32)
	if _, e = rand.Read(deviceKey); e != nil {
		t.Fatal(e)
	}
	if _, e = rand.Read(signingKey); e != nil {
		t.Fatal(e)
	}
	f.keys = Keys{DeviceKey: deviceKey, CurrentSigningKeyID: "v1", SigningKeys: map[string][]byte{"v1": signingKey}}
	authority, e := WalletAuthority(f.keys)
	if e != nil {
		t.Fatal(e)
	}
	f.awards, e = wallet.NewOnboardingService(f.walletPool, time.Now, authority)
	if e != nil {
		t.Fatal(e)
	}
	f.service, e = NewService(f.identityPool, time.Now, f.awards, f.keys)
	if e != nil {
		t.Fatal(e)
	}
	f.input = PolicyInput{Version: "synthetic-v1", Active: true, WelcomePoints: 10, ReferralSenderPoints: 20, ReferralRecipientPoints: 30, WelcomeExpirySeconds: 86400, ReferralExpirySeconds: 172800, WelcomeDeviceAccountLimit: 1, RequireDistinctReferralDevice: true}
	f.publishConsent(t, "terms-v1", "privacy-v1")
	return f
}
func (f *rewardFixture) publishConsent(t *testing.T, terms, privacy string) {
	t.Helper()
	var rev int64
	if e := f.root.QueryRow(f.ctx, `SELECT COALESCE((SELECT revision FROM configuration.snapshots WHERE tenant_id=$1 AND country='IN'),0)`, f.tenant).Scan(&rev); e != nil {
		t.Fatal(e)
	}
	now := time.Now().UTC()
	// This isolated fixture supplies already-published CMS policy; actual reward
	// amounts still pass the real independently approved PolicyService below.
	snapshot := map[string]any{"tenant_id": f.tenant, "country": "IN", "revision": rev + 1, "published_at": now, "consent_policies": []map[string]any{{"purpose": "TERMS_OF_SERVICE", "policy_version": terms, "required": true}, {"purpose": "PRIVACY_POLICY", "policy_version": privacy, "required": true}, {"purpose": "ANALYTICS", "policy_version": "optional-v1", "required": false}}}
	raw, _ := json.Marshal(snapshot)
	if _, e := f.root.Exec(f.ctx, `INSERT INTO configuration.snapshots(tenant_id,country,revision,document,published_at) VALUES($1,'IN',$2,$3,$4) ON CONFLICT(tenant_id,country) DO UPDATE SET revision=EXCLUDED.revision,document=EXCLUDED.document,published_at=EXCLUDED.published_at`, f.tenant, rev+1, raw, now); e != nil {
		t.Fatal(e)
	}
}
func (f *rewardFixture) publish(t *testing.T) {
	t.Helper()
	raw, _ := json.Marshal(f.input)
	if e := f.policy.Apply(f.ctx, Authorization{TenantID: f.tenant, Country: "IN", ChangeID: uuid.NewString(), RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), Reason: "Independent synthetic policy fixture"}, PublishPolicy, uuid.NewString(), raw); e != nil {
		t.Fatal(e)
	}
	f.input.ExpectedRevision++
}
func (f *rewardFixture) exchange(t *testing.T, device string) identity.TrustedIdentity {
	t.Helper()
	a, e := f.identity.Exchange(f.ctx, identity.ExchangeInput{Provider: "firebase", ProviderToken: "synthetic-" + uuid.NewString(), Country: "IN", DeviceID: device})
	if e != nil {
		t.Fatal(e)
	}
	return identity.TrustedIdentity{TenantID: a.TenantID, Country: a.Country, Subject: a.IdentityID, Session: a.Session.ID}
}
func (f *rewardFixture) consent(t *testing.T, s identity.TrustedIdentity) {
	t.Helper()
	for _, c := range []identity.ConsentUpdate{{Purpose: identity.ConsentTermsOfService, PolicyVersion: "terms-v1", Granted: true}, {Purpose: identity.ConsentPrivacyPolicy, PolicyVersion: "privacy-v1", Granted: true}, {Purpose: identity.ConsentAnalytics, PolicyVersion: "optional-v1", Granted: false}, {Purpose: identity.ConsentLocationServiceability, PolicyVersion: "optional-v1", Granted: false}} {
		if _, e := f.identity.RecordConsent(f.ctx, s, c); e != nil {
			t.Fatal(e)
		}
	}
}
func (f *rewardFixture) profile(t *testing.T, s identity.TrustedIdentity) {
	t.Helper()
	_, p, e := f.identity.Principal(f.ctx, s)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = f.identity.UpdateProfile(f.ctx, s, identity.ProfileUpdate{DisplayName: "Synthetic Customer", Locale: "en", TimeZone: "Asia/Kolkata", Version: p.Version}); e != nil {
		t.Fatal(e)
	}
}
func walletScope(s identity.TrustedIdentity) wallet.Scope {
	return wallet.Scope{TenantID: s.TenantID, Country: s.Country, CustomerID: s.Subject}
}
func (f *rewardFixture) refer(t *testing.T, from, to identity.TrustedIdentity) {
	t.Helper()
	v, e := f.points.Experience(walletScope(from))
	if e != nil {
		t.Fatal(e)
	}
	if _, _, e = f.points.ApplyReferral(walletScope(to), uuid.NewString(), v.Referral.Code); e != nil {
		t.Fatal(e)
	}
}
func (f *rewardFixture) balance(t *testing.T, s identity.TrustedIdentity, want int64) {
	t.Helper()
	v, e := f.points.Account(walletScope(s))
	if e != nil || v.Balance != want {
		t.Fatal("unexpected actual points balance", v, e, "want", want)
	}
}
func (f *rewardFixture) count(t *testing.T, table string, s identity.TrustedIdentity, want int) {
	t.Helper()
	var got int
	if e := f.root.QueryRow(f.ctx, `SELECT count(*) FROM `+table+` WHERE tenant_id=$1 AND customer_identity_id=$2`, s.TenantID, s.Subject).Scan(&got); e != nil || got != want {
		t.Fatal(table, got, want, e)
	}
}

func TestPostgresRegistrationOnboardingUsesServerFactsAndAtomicScopedRewards(t *testing.T) {
	ctx, root := rewardDatabase(t)
	t.Run("actual-registration-welcome-onboarding-pair-replay-and-policy-disable", func(t *testing.T) {
		f := newRewardFixture(t, ctx, root)
		referrer := f.exchange(t, "referrer-device")
		f.publish(t)
		customer := f.exchange(t, "customer-device")
		if e := f.service.Ready(ctx); e != nil {
			t.Fatal(e)
		}
		if _, e := f.service.Register(ctx, customer); !errors.Is(e, ErrIneligible) {
			t.Fatal("missing mandatory consent rewarded", e)
		}
		f.consent(t, customer)
		v, e := f.service.Register(ctx, customer)
		if e != nil || v.State != "SETTLED" || v.WelcomePoints != 10 {
			t.Fatal(v, e)
		}
		f.balance(t, customer, 10)
		if _, e = f.service.CompleteOnboarding(ctx, customer); !errors.Is(e, ErrIneligible) {
			t.Fatal("incomplete profile rewarded referral", e)
		}
		f.refer(t, referrer, customer)
		f.profile(t, customer)
		v, e = f.service.CompleteOnboarding(ctx, customer)
		if e != nil || v.WelcomeState != "ALREADY_AWARDED" || v.ReferralPoints != 30 {
			t.Fatal(v, e)
		}
		f.balance(t, customer, 40)
		f.balance(t, referrer, 20)
		f.count(t, "wallet.registration_reward_claims", customer, 2)
		repeat, e := f.service.CompleteOnboarding(ctx, customer)
		if e != nil || repeat.CompletionID != v.CompletionID || repeat.State != v.State || repeat.WelcomePoints != v.WelcomePoints || repeat.ReferralPoints != v.ReferralPoints || !repeat.WelcomeExpiresAt.Equal(*v.WelcomeExpiresAt) || !repeat.ReferralExpiresAt.Equal(*v.ReferralExpiresAt) {
			t.Fatal("settled replay changed", repeat, v, e)
		}
		before, _ := f.points.Account(walletScope(customer))
		if _, e = f.points.ActivateReferral(walletScope(customer), "late-first-purchase"); !errors.Is(e, wallet.ErrRewardNotEligible) {
			t.Fatal("new registration fell back to legacy first-purchase", e)
		}
		after, _ := f.points.Account(walletScope(customer))
		if after.Balance != before.Balance {
			t.Fatal("legacy doublecredit")
		}
		f.input.Active = false
		f.input.Version = "synthetic-disabled"
		f.publish(t)
		status, e := f.service.Status(ctx, customer)
		if e != nil || status.Configured || status.Onboarding.State != "SETTLED" {
			t.Fatal("paid history lost after disable", status, e)
		}
		if _, e = f.points.ActivateReferral(walletScope(customer), "after-policy-disable"); !errors.Is(e, wallet.ErrRewardNotEligible) {
			t.Fatal("disabled policy reactivated legacy", e)
		}
		f.balance(t, customer, 40)
	})
	t.Run("original-registration-device-cap-survives-new-session", func(t *testing.T) {
		f := newRewardFixture(t, ctx, root)
		f.publish(t)
		a := f.exchange(t, "shared-device")
		b := f.exchange(t, "shared-device")
		f.consent(t, a)
		f.consent(t, b)
		v, e := f.service.Register(ctx, a)
		if e != nil || v.WelcomeState != "AWARDED" {
			t.Fatal(v, e)
		}
		v, e = f.service.Register(ctx, b)
		if e != nil || v.WelcomeState != "DEVICE_LIMIT" || v.WelcomePoints != 0 {
			t.Fatal(v, e)
		}
		f.balance(t, a, 10)
		f.balance(t, b, 0)
		// The first source is immutable and the consumed decision cannot be retried
		// by presenting a fresh installation/session or changed reward policy.
		if _, e = root.Exec(ctx, `UPDATE identity.sessions SET device_id='replacement' WHERE id=$1`, b.Session); e == nil {
			t.Fatal("original device changed")
		}
	})
	t.Run("same-referrer-device-rejected-and-cross-scope-session-denied", func(t *testing.T) {
		f := newRewardFixture(t, ctx, root)
		peer := f.exchange(t, "same-device")
		f.publish(t)
		customer := f.exchange(t, "same-device")
		f.consent(t, customer)
		f.profile(t, customer)
		f.refer(t, peer, customer)
		if _, e := f.service.CompleteOnboarding(ctx, customer); !errors.Is(e, ErrPending) {
			t.Fatal("same-device referral not blocked", e)
		}
		f.balance(t, peer, 0)
		f.balance(t, customer, 0)
		bad := customer
		bad.Country = "NG"
		if _, e := f.service.Register(ctx, bad); e == nil {
			t.Fatal("cross-country session accepted")
		}
		bad = customer
		bad.Session = peer.Session
		if _, e := f.service.Register(ctx, bad); e == nil {
			t.Fatal("other subject session accepted")
		}
		bad = customer
		bad.TenantID = uuid.NewString()
		if _, e := f.service.Register(ctx, bad); e == nil {
			t.Fatal("other tenant accepted")
		}
	})
	t.Run("concurrent-original-completion-and-pair-never-double-credit", func(t *testing.T) {
		f := newRewardFixture(t, ctx, root)
		peer := f.exchange(t, "concurrent-peer")
		f.publish(t)
		customer := f.exchange(t, "concurrent-customer")
		f.consent(t, customer)
		f.profile(t, customer)
		f.refer(t, peer, customer)
		var wg sync.WaitGroup
		failures := make(chan error, 8)
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, e := f.service.CompleteOnboarding(ctx, customer)
				if e != nil && !errors.Is(e, ErrPending) {
					failures <- e
				}
			}()
		}
		wg.Wait()
		close(failures)
		for e := range failures {
			t.Fatal(e)
		}
		v, e := f.service.CompleteOnboarding(ctx, customer)
		if e != nil || v.State != "SETTLED" {
			t.Fatal(v, e)
		}
		f.balance(t, customer, 40)
		f.balance(t, peer, 20)
		f.count(t, "wallet.registration_reward_claims", customer, 2)
	})
}

type loseRewardACK struct {
	*wallet.OnboardingService
	lose atomic.Bool
}

func (w *loseRewardACK) AwardOnboardingReward(ctx context.Context, id string) (wallet.OnboardingReceipt, bool, error) {
	r, replay, e := w.OnboardingService.AwardOnboardingReward(ctx, id)
	if e == nil && w.lose.CompareAndSwap(true, false) {
		return wallet.OnboardingReceipt{}, false, errors.New("synthetic committed acknowledgement lost")
	}
	return r, replay, e
}
func TestPostgresRegistrationRewardLostAcknowledgementRestartAndImmutablePolicy(t *testing.T) {
	ctx, root := rewardDatabase(t)
	t.Run("committed-wallet-ack-loss-recovered-by-independent-receipt", func(t *testing.T) {
		f := newRewardFixture(t, ctx, root)
		peer := f.exchange(t, "ack-peer")
		f.publish(t)
		customer := f.exchange(t, "ack-customer")
		f.consent(t, customer)
		f.profile(t, customer)
		f.refer(t, peer, customer)
		lost := &loseRewardACK{OnboardingService: f.awards}
		lost.lose.Store(true)
		s, _ := NewService(f.identityPool, time.Now, lost, f.keys)
		v, e := s.CompleteOnboarding(ctx, customer)
		if e != nil || v.State != "SETTLED" {
			t.Fatal(v, e)
		}
		fresh, _ := NewService(f.identityPool, time.Now, f.awards, f.keys)
		v, e = fresh.CompleteOnboarding(ctx, customer)
		if e != nil || v.WelcomePoints != 10 || v.ReferralPoints != 30 {
			t.Fatal(v, e)
		}
		f.balance(t, customer, 40)
		f.balance(t, peer, 20)
	})
	t.Run("restart-replays-original-authorized-policy-and-expiry", func(t *testing.T) {
		f := newRewardFixture(t, ctx, root)
		f.publish(t)
		customer := f.exchange(t, "restart-customer")
		f.consent(t, customer)
		original, e := f.service.authorize(ctx, customer, Registration)
		if e != nil {
			t.Fatal(e)
		}
		var terms completionTerms
		if !decode(original.raw, &terms) {
			t.Fatal("invalid fixture originalterms")
		}
		f.input.Version = "synthetic-v2"
		f.input.WelcomePoints = 99
		f.input.WelcomeExpirySeconds = 172800
		f.publish(t)
		fresh, _ := NewService(f.identityPool, time.Now, f.awards, f.keys)
		done, e := fresh.RunOnce(ctx, 10)
		if e != nil || done != 1 {
			t.Fatal(done, e)
		}
		v, e := fresh.Register(ctx, customer)
		want := terms.OccurredAt.Add(86400 * time.Second)
		if e != nil || v.WelcomePoints != 10 || v.WelcomeExpiresAt == nil || !v.WelcomeExpiresAt.Equal(want) {
			t.Fatal("original policy repriced/expiry renewed", v, e)
		}
		f.balance(t, customer, 10)
	})
	t.Run("wallet-batch-failure-rolls-back-both-parties-and-restarts-once", func(t *testing.T) {
		f := newRewardFixture(t, ctx, root)
		peer := f.exchange(t, "atomic-peer")
		f.publish(t)
		customer := f.exchange(t, "atomic-customer")
		f.consent(t, customer)
		f.profile(t, customer)
		f.refer(t, peer, customer)
		row, e := f.service.authorize(ctx, customer, Onboarding)
		if e != nil {
			t.Fatal(e)
		}
		if _, e = root.Exec(ctx, `CREATE FUNCTION wallet.synthetic_fail_registration_batch() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN RAISE EXCEPTION 'synthetic batch fault';END$$;CREATE TRIGGER synthetic_fail_registration_batch BEFORE INSERT ON wallet.registration_reward_batches FOR EACH ROW EXECUTE FUNCTION wallet.synthetic_fail_registration_batch()`); e != nil {
			t.Fatal(e)
		}
		_, _, e = f.awards.AwardOnboardingReward(ctx, row.id)
		if e == nil {
			t.Fatal("batch fault accepted")
		}
		f.balance(t, customer, 0)
		f.balance(t, peer, 0)
		f.count(t, "wallet.registration_reward_claims", customer, 0)
		if _, e = root.Exec(ctx, `DROP TRIGGER synthetic_fail_registration_batch ON wallet.registration_reward_batches;DROP FUNCTION wallet.synthetic_fail_registration_batch()`); e != nil {
			t.Fatal(e)
		}
		done, e := f.service.RunOnce(ctx, 10)
		if e != nil || done != 1 {
			t.Fatal(done, e)
		}
		f.balance(t, customer, 40)
		f.balance(t, peer, 20)
	})
}

func TestPostgresRegistrationRewardRevalidatesConsentPrivacyAndPrivateSource(t *testing.T) {
	ctx, root := rewardDatabase(t)
	t.Run("current-required-version-and-withdrawal-block-pending-credit", func(t *testing.T) {
		f := newRewardFixture(t, ctx, root)
		f.publish(t)
		customer := f.exchange(t, "consent-review-device")
		f.consent(t, customer)
		row, e := f.service.authorize(ctx, customer, Registration)
		if e != nil {
			t.Fatal(e)
		}
		f.publishConsent(t, "terms-v2", "privacy-v1")
		if _, _, e = f.awards.AwardOnboardingReward(ctx, row.id); !errors.Is(e, ErrIneligible) {
			t.Fatal("obsolete required consent rewarded", e)
		}
		f.balance(t, customer, 0)
		if _, e = f.identity.RecordConsent(ctx, customer, identity.ConsentUpdate{Purpose: identity.ConsentTermsOfService, PolicyVersion: "terms-v1", Granted: true}); !errors.Is(e, identity.ErrInvalidInput) {
			t.Fatal("stale required acceptance accepted", e)
		}
		if _, e = f.identity.RecordConsent(ctx, customer, identity.ConsentUpdate{Purpose: identity.ConsentTermsOfService, PolicyVersion: "terms-v2", Granted: true}); e != nil {
			t.Fatal(e)
		}
		if _, e = f.identity.RecordConsent(ctx, customer, identity.ConsentUpdate{Purpose: identity.ConsentPrivacyPolicy, PolicyVersion: "privacy-v1", Granted: false}); e != nil {
			t.Fatal(e)
		}
		if _, _, e = f.awards.AwardOnboardingReward(ctx, row.id); !errors.Is(e, ErrIneligible) {
			t.Fatal("withdrawn privacy consent rewarded", e)
		}
		if _, e = f.identity.RecordConsent(ctx, customer, identity.ConsentUpdate{Purpose: identity.ConsentPrivacyPolicy, PolicyVersion: "privacy-v1", Granted: true}); e != nil {
			t.Fatal(e)
		}
		if _, _, e = f.awards.AwardOnboardingReward(ctx, row.id); e != nil {
			t.Fatal("current requirements plus historical authorization did not recover", e)
		}
		f.balance(t, customer, 10)
	})
	t.Run("identity-disable-and-effective-deletion-block-financial-effects", func(t *testing.T) {
		for _, reason := range []string{"disabled", "deleted"} {
			t.Run(reason, func(t *testing.T) {
				f := newRewardFixture(t, ctx, root)
				f.publish(t)
				customer := f.exchange(t, "blocked-"+reason)
				f.consent(t, customer)
				row, e := f.service.authorize(ctx, customer, Registration)
				if e != nil {
					t.Fatal(e)
				}
				if reason == "disabled" {
					_, e = root.Exec(ctx, `UPDATE identity.identities SET disabled_at=clock_timestamp() WHERE id=$1`, customer.Subject)
				} else {
					_, e = root.Exec(ctx, `INSERT INTO identity.account_deletion_requests(id,identity_id,status,reason,requested_at,effective_at) VALUES($1,$2,'SCHEDULED','Synthetic effective deletion',clock_timestamp()-interval '1 hour',clock_timestamp()-interval '1 minute')`, uuid.NewString(), customer.Subject)
				}
				if e != nil {
					t.Fatal(e)
				}
				if _, _, e = f.awards.AwardOnboardingReward(ctx, row.id); !errors.Is(e, ErrIneligible) {
					t.Fatal("blocked subject rewarded", e)
				}
				f.balance(t, customer, 0)
			})
		}
	})
	t.Run("tampered-seal-is-not-wallet-authority-and-private-raw-data-denied", func(t *testing.T) {
		f := newRewardFixture(t, ctx, root)
		f.publish(t)
		customer := f.exchange(t, "tampered-device")
		f.consent(t, customer)
		row, e := f.service.authorize(ctx, customer, Registration)
		if e != nil {
			t.Fatal(e)
		}
		if _, e = f.identityPool.Exec(ctx, `UPDATE identity.registration_reward_completions SET authorized_terms=jsonb_set(authorized_terms,'{policy,welcome_points}','10000') WHERE id=$1`, row.id); e == nil {
			t.Fatal("identity runtime rewrote sealed source")
		}
		if _, e = root.Exec(ctx, `UPDATE identity.registration_reward_completions SET authorized_terms=jsonb_set(authorized_terms,'{policy,welcome_points}','10000') WHERE id=$1`, row.id); e != nil {
			t.Fatal(e)
		}
		if _, _, e = f.awards.AwardOnboardingReward(ctx, row.id); !errors.Is(e, ErrIneligible) {
			t.Fatal("forged authorized terms rewarded", e)
		}
		f.balance(t, customer, 0)
		if _, e = f.walletPool.Exec(ctx, `SELECT device_id FROM identity.sessions LIMIT 0`); e == nil {
			t.Fatal("wallet read raw device")
		}
		if _, e = f.walletPool.Exec(ctx, `SELECT digest FROM identity.refresh_tokens LIMIT 0`); e == nil {
			t.Fatal("wallet read refresh secrets")
		}
		if _, e = f.walletPool.Exec(ctx, `SELECT email FROM identity.profiles LIMIT 0`); e == nil {
			t.Fatal("wallet read contacts")
		}
	})
	t.Run("legacy-first-purchase-already-awarded-is-not-awarded-again", func(t *testing.T) {
		f := newRewardFixture(t, ctx, root)
		peer := f.exchange(t, "legacy-peer")
		customer := f.exchange(t, "legacy-customer")
		f.refer(t, peer, customer)
		legacy, _ := wallet.NewPostgresService(f.walletPool, time.Now, wallet.RewardPolicy{ReferralSenderPoints: 7, ReferralRecipientPoints: 9, ReferralExpiry: 24 * time.Hour}, wallet.Program{ReferralBaseURL: "https://synthetic.invalid/ref"})
		if _, e := legacy.ActivateReferral(walletScope(customer), "synthetic-historical-purchase"); e != nil {
			t.Fatal(e)
		}
		f.publish(t)
		f.consent(t, customer)
		f.profile(t, customer)
		if _, e := f.service.CompleteOnboarding(ctx, customer); !errors.Is(e, ErrIneligible) {
			t.Fatal("old identity retro-enrolled", e)
		}
		f.balance(t, peer, 7)
		f.balance(t, customer, 9)
	})
	t.Run("expired-original-grant-is-not-renewed-by-recovery", func(t *testing.T) {
		f := newRewardFixture(t, ctx, root)
		f.input.WelcomeExpirySeconds = 1
		f.publish(t)
		customer := f.exchange(t, "expired-original")
		f.consent(t, customer)
		row, e := f.service.authorize(ctx, customer, Registration)
		if e != nil {
			t.Fatal(e)
		}
		authority, _ := WalletAuthority(f.keys)
		future, _ := wallet.NewOnboardingService(f.walletPool, func() time.Time { return time.Now().Add(time.Hour) }, authority)
		receipt, _, e := future.AwardOnboardingReward(ctx, row.id)
		if e != nil || len(receipt.Credits) != 1 {
			t.Fatal(receipt, e)
		}
		f.balance(t, customer, 0)
		var credits, expiries int
		if e = root.QueryRow(ctx, `SELECT count(*) FILTER(WHERE entry_type='CREDIT'),count(*) FILTER(WHERE entry_type='EXPIRY') FROM wallet.ledger_entries WHERE tenant_id=$1 AND customer_identity_id=$2`, customer.TenantID, customer.Subject).Scan(&credits, &expiries); e != nil || credits != 1 || expiries != 1 {
			t.Fatal(credits, expiries, e)
		}
	})
	t.Run("authority-grant-revocation-fails-readiness", func(t *testing.T) {
		f := newRewardFixture(t, ctx, root)
		if e := f.service.Ready(ctx); e != nil {
			t.Fatal(e)
		}
		if _, e := root.Exec(ctx, `REVOKE SELECT ON identity.registration_reward_completion_authority FROM planext4u_wallet_runtime`); e != nil {
			t.Fatal(e)
		}
		defer root.Exec(ctx, `GRANT SELECT ON identity.registration_reward_completion_authority TO planext4u_wallet_runtime`)
		if e := f.awards.Ready(ctx); e == nil {
			t.Fatal("revoked source authority still ready")
		}
	})
}

func TestPostgresRegistrationRewardAutomaticObserverAndSharedDeviceConcurrency(t *testing.T) {
	ctx, root := rewardDatabase(t)
	t.Run("postcommit-observer-registers-and-awards-onboarding-without-client-success-flag", func(t *testing.T) {
		f := newRewardFixture(t, ctx, root)
		peer := f.exchange(t, "observer-peer")
		f.publish(t)
		f.identity.SetRewardObserver(func(call context.Context, trusted identity.TrustedIdentity, onboarding bool) {
			_, _ = f.service.Register(call, trusted)
			if onboarding {
				_, _ = f.service.CompleteOnboarding(call, trusted)
			}
		})
		customer := f.exchange(t, "observer-new-customer")
		f.refer(t, peer, customer)
		f.consent(t, customer)
		f.balance(t, customer, 10)
		f.balance(t, peer, 0)
		f.profile(t, customer)
		f.balance(t, customer, 40)
		f.balance(t, peer, 20)
		status, e := f.service.Status(ctx, customer)
		if e != nil || status.Registration.State != "SETTLED" || status.Onboarding.State != "SETTLED" {
			t.Fatal(status, e)
		}
	})
	t.Run("two-new-accounts-cannot-race-the-device-budget", func(t *testing.T) {
		f := newRewardFixture(t, ctx, root)
		f.publish(t)
		a := f.exchange(t, "concurrent-shared-device")
		b := f.exchange(t, "concurrent-shared-device")
		f.consent(t, a)
		f.consent(t, b)
		var wg sync.WaitGroup
		results := make(chan error, 2)
		for _, customer := range []identity.TrustedIdentity{a, b} {
			wg.Add(1)
			go func() { defer wg.Done(); _, e := f.service.Register(ctx, customer); results <- e }()
		}
		wg.Wait()
		close(results)
		for e := range results {
			if e != nil {
				t.Fatal(e)
			}
		}
		var awarded, limited int
		if e := root.QueryRow(ctx, `SELECT count(*) FILTER(WHERE outcome='AWARDED'),count(*) FILTER(WHERE outcome='DEVICE_LIMIT') FROM wallet.registration_welcome_guards WHERE tenant_id=$1`, f.tenant).Scan(&awarded, &limited); e != nil || awarded != 1 || limited != 1 {
			t.Fatal(awarded, limited, e)
		}
	})
}

type temporarilyUnavailableAward struct{ *wallet.OnboardingService }

func (w temporarilyUnavailableAward) AwardOnboardingReward(context.Context, string) (wallet.OnboardingReceipt, bool, error) {
	return wallet.OnboardingReceipt{}, false, ErrUnavailable
}
func TestPostgresRegistrationRewardHTTPPendingAndExplicitRecovery(t *testing.T) {
	ctx, root := rewardDatabase(t)
	f := newRewardFixture(t, ctx, root)
	f.publish(t)
	customer := f.exchange(t, "http-pending-customer")
	f.consent(t, customer)
	unavailable, _ := NewService(f.identityPool, time.Now, temporarilyUnavailableAward{f.awards}, f.keys)
	h, _ := NewHandler(unavailable)
	request := func(method, path, body string) *http.Request {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("X-Planext4u-Tenant", customer.TenantID)
		r.Header.Set("X-Planext4u-Country", customer.Country)
		r.Header.Set("X-Planext4u-Subject", customer.Subject)
		r.Header.Set("X-Planext4u-Session", customer.Session)
		return r
	}
	response := httptest.NewRecorder()
	h.ServeHTTP(response, request("POST", "/v1/me/registration-rewards", " { } "))
	var pending View
	if response.Code != 202 || json.Unmarshal(response.Body.Bytes(), &pending) != nil || pending.CompletionID == "" || pending.EventKind != Registration || pending.State != "PENDING" {
		t.Fatal(response.Code, response.Body.String())
	}
	f.balance(t, customer, 0)
	h, _ = NewHandler(f.service)
	response = httptest.NewRecorder()
	h.ServeHTTP(response, request("POST", "/v1/me/registration-rewards", "{}"))
	var settled View
	if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &settled) != nil || settled.CompletionID != pending.CompletionID || settled.WelcomePoints != 10 || settled.State != "SETTLED" {
		t.Fatal(response.Code, response.Body.String())
	}
	f.balance(t, customer, 10)
	response = httptest.NewRecorder()
	h.ServeHTTP(response, request("GET", "/v1/me/onboarding-rewards", ""))
	if response.Code != 200 {
		t.Fatal(response.Code, response.Body.String())
	}
	if strings.Contains(response.Body.String(), "private_device") || strings.Contains(response.Body.String(), customer.Session) || strings.Contains(response.Body.String(), "authority_seal") {
		t.Fatal("private source in public response")
	}
}

func TestPostgresRegistrationRewardWorkerClocksAndExpiryAfterAccountLock(t *testing.T) {
	ctx, root := rewardDatabase(t)
	t.Run("immediate-restart-claims-with-negative-and-positive-host-clock-offsets", func(t *testing.T) {
		for _, offset := range []time.Duration{-24 * time.Hour, -time.Second, 0, time.Second, 2 * time.Hour} {
			t.Run(offset.String(), func(t *testing.T) {
				f := newRewardFixture(t, ctx, root)
				f.publish(t)
				customer := f.exchange(t, "worker-clock-"+offset.String())
				f.consent(t, customer)
				original, e := f.service.authorize(ctx, customer, Registration)
				if e != nil {
					t.Fatal(e)
				}
				cfg := f.identityPool.Config()
				cfg.MaxConns = 1
				single, e := pgxpool.NewWithConfig(ctx, cfg)
				if e != nil {
					t.Fatal(e)
				}
				defer single.Close()
				worker, _ := NewService(single, func() time.Time { return time.Now().Add(offset) }, f.awards, f.keys)
				done, e := worker.RunOnce(ctx, 1)
				if e != nil || done != 1 {
					t.Fatal("new DB-clock authorization not immediately claimed", offset, done, e)
				}
				v, e := f.service.Register(ctx, customer)
				if e != nil || v.CompletionID != original.id || v.WelcomePoints != 10 {
					t.Fatal(v, e)
				}
				f.balance(t, customer, 10)
			})
		}
	})
	t.Run("original-expiry-crossing-a-real-account-lock-is-expired-before-balance-visible", func(t *testing.T) {
		f := newRewardFixture(t, ctx, root)
		f.input.WelcomeExpirySeconds = 1
		f.publish(t)
		customer := f.exchange(t, "account-lock-expiry")
		f.consent(t, customer)
		original, e := f.service.authorize(ctx, customer, Registration)
		if e != nil {
			t.Fatal(e)
		}
		var terms completionTerms
		if !decode(original.raw, &terms) {
			t.Fatal("invalid original authorization")
		}
		if _, e = f.points.Account(walletScope(customer)); e != nil {
			t.Fatal(e)
		}
		blocker, e := root.Begin(ctx)
		if e != nil {
			t.Fatal(e)
		}
		defer blocker.Rollback(ctx)
		var balance int64
		if e = blocker.QueryRow(ctx, `SELECT balance_points FROM wallet.accounts WHERE tenant_id=$1 AND country=$2 AND customer_identity_id=$3 FOR UPDATE`, customer.TenantID, customer.Country, customer.Subject).Scan(&balance); e != nil {
			t.Fatal(e)
		}
		type outcome struct {
			r wallet.OnboardingReceipt
			e error
		}
		finished := make(chan outcome, 1)
		go func() { r, _, e := f.awards.AwardOnboardingReward(ctx, original.id); finished <- outcome{r, e} }()
		until := time.Now().Add(3 * time.Second)
		locked := false
		for time.Now().Before(until) {
			if e = root.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND query LIKE '%wallet.accounts%' AND query LIKE '%FOR UPDATE%')`).Scan(&locked); e != nil {
				t.Fatal(e)
			}
			if locked {
				break
			}
			select {
			case early := <-finished:
				t.Fatal("award did not wait for actual account row", early.e)
			case <-time.After(5 * time.Millisecond):
			}
		}
		if !locked {
			t.Fatal("wallet did not reach locked account")
		}
		expiry := terms.OccurredAt.Add(time.Second)
		if _, e = blocker.Exec(ctx, `SELECT pg_sleep(GREATEST(0,EXTRACT(EPOCH FROM ($1::timestamptz-clock_timestamp())))+0.025)`, expiry); e != nil {
			t.Fatal(e)
		}
		var released time.Time
		if e = blocker.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&released); e != nil {
			t.Fatal(e)
		}
		if e = blocker.Commit(ctx); e != nil {
			t.Fatal(e)
		}
		result := <-finished
		if result.e != nil || len(result.r.Credits) != 1 {
			t.Fatal(result.r, result.e)
		}
		// Read persisted balance directly before Account/Redeem could lazily expire it.
		if e = root.QueryRow(ctx, `SELECT balance_points FROM wallet.accounts WHERE tenant_id=$1 AND country=$2 AND customer_identity_id=$3`, customer.TenantID, customer.Country, customer.Subject).Scan(&balance); e != nil || balance != 0 {
			t.Fatal("expired points became visible after lock wait", balance, e)
		}
		credit := result.r.Credits[0].Entry
		if credit.OriginalExpiryAt == nil || !credit.OriginalExpiryAt.Equal(expiry) || credit.CreatedAt.Before(released) {
			t.Fatal("lock wait renewed expiry or reused pre-wait processing time", credit, released)
		}
		var expiries int
		if e = root.QueryRow(ctx, `SELECT count(*) FROM wallet.ledger_entries WHERE tenant_id=$1 AND country=$2 AND customer_identity_id=$3 AND entry_type='EXPIRY'`, customer.TenantID, customer.Country, customer.Subject).Scan(&expiries); e != nil || expiries != 1 {
			t.Fatal(expiries, e)
		}
	})
}
