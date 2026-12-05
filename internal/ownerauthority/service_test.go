package ownerauthority

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

type memoryRepository struct {
	mu      sync.Mutex
	records map[string]Record
	order   []string
	saves   int
}

func newMemoryRepository() *memoryRepository                     { return &memoryRepository{records: map[string]Record{}} }
func (repository *memoryRepository) Ready(context.Context) error { return nil }
func (repository *memoryRepository) Create(_ context.Context, value Record) error {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	if _, ok := repository.records[value.ID]; !ok {
		repository.records[value.ID] = value
		repository.order = append(repository.order, value.ID)
	}
	return nil
}
func (repository *memoryRepository) Get(_ context.Context, scope Scope, id string) (Record, error) {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	value, ok := repository.records[id]
	if !ok || value.Scope != scope {
		return Record{}, ErrNotFound
	}
	return value, nil
}
func (repository *memoryRepository) Current(_ context.Context, scope Scope) (Record, error) {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	for i := len(repository.order) - 1; i >= 0; i-- {
		value := repository.records[repository.order[i]]
		if value.Scope == scope {
			return value, nil
		}
	}
	return Record{}, ErrNotFound
}
func (repository *memoryRepository) Save(_ context.Context, value Record, revision int64) error {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	old, ok := repository.records[value.ID]
	if !ok || old.Scope != value.Scope {
		return ErrNotFound
	}
	if old.Revision != revision {
		return ErrConflict
	}
	value.Revision++
	repository.records[value.ID] = value
	repository.saves++
	return nil
}
func (repository *memoryRepository) Checked(_ context.Context, scope Scope, id string, now time.Time) error {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	value, exists := repository.records[id]
	if !exists || value.Scope != scope {
		return ErrNotFound
	}
	value.UpdatedAt = now
	repository.records[id] = value
	return nil
}
func (repository *memoryRepository) Expire(_ context.Context, now time.Time, limit int) (int, error) {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	count := 0
	for id, value := range repository.records {
		if count >= limit {
			break
		}
		if value.Status == "VERIFIED" && (value.VerifiedUntil == nil || !value.VerifiedUntil.After(now)) || (value.Status == "CREATING" || value.Status == "PENDING") && !value.ExpiresAt.After(now) {
			value.Status = "EXPIRED"
			value.Revision++
			value.UpdatedAt = now
			repository.records[id] = value
			count++
		}
	}
	return count, nil
}
func (repository *memoryRepository) Candidates(_ context.Context, before time.Time, limit int) ([]Record, error) {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	values := []Record{}
	for _, value := range repository.records {
		if len(values) >= limit {
			break
		}
		if (value.Status == "CREATING" || value.Status == "PENDING" || value.Status == "VERIFIED") && !value.UpdatedAt.After(before) {
			values = append(values, value)
		}
	}
	return values, nil
}

type fakeProvider struct {
	mu                      sync.Mutex
	result                  Result
	startCalls, statusCalls int
	err                     error
	clock                   func() time.Time
	name                    string
}

func (provider *fakeProvider) Start(_ context.Context, scope Scope, id, name string) (Result, error) {
	provider.mu.Lock()
	defer provider.mu.Unlock()
	provider.startCalls++
	provider.name = name
	if provider.err != nil {
		return Result{}, provider.err
	}
	if provider.result.SessionID == "" {
		provider.result = Result{SessionID: id, TenantID: scope.TenantID, Country: scope.Country, SubjectID: scope.Subject, ProviderID: "provider_" + id, Status: "PENDING", ContinueURL: "https://verify.example.test/owner/session", ExpiresAt: provider.clock().Add(time.Hour)}
	}
	return provider.result, nil
}
func (provider *fakeProvider) Status(context.Context, Scope, string, string) (Result, error) {
	provider.mu.Lock()
	defer provider.mu.Unlock()
	provider.statusCalls++
	return provider.result, provider.err
}
func ownerFixture(t *testing.T) (*Service, *memoryRepository, *fakeProvider, *time.Time, Scope) {
	t.Helper()
	now := time.Date(2026, 11, 4, 15, 0, 0, 0, time.UTC)
	repo := newMemoryRepository()
	provider := &fakeProvider{clock: func() time.Time { return now }}
	service, _ := NewService(repo, provider, func() time.Time { return now })
	return service, repo, provider, &now, Scope{TenantID: uuid.NewString(), Country: "IN", Subject: uuid.NewString()}
}
func verifyResult(provider *fakeProvider, now time.Time, name string) {
	provider.mu.Lock()
	defer provider.mu.Unlock()
	until := now.Add(time.Hour)
	provider.result.Status = "VERIFIED"
	provider.result.LegalName = name
	provider.result.NameMatched = true
	provider.result.VerifiedUntil = &until
	provider.result.AttestationReference = "attestation-owner-001"
	provider.result.ContinueURL = ""
}

func TestHostedOwnerVerificationRetriesRevocationAndPrivacy(t *testing.T) {
	ctx := context.Background()
	service, repo, provider, now, scope := ownerFixture(t)
	value, err := service.Start(ctx, scope, "owner-start-stable-key01", "  Asha Example ")
	if err != nil || value.Status != "PENDING" || value.ContinueURL == "" || !value.ExpiresAt.Equal(now.Add(30*time.Minute)) {
		t.Fatalf("pending: %+v %v", value, err)
	}
	if _, err := service.Start(ctx, scope, "owner-start-stable-key01", "asha example"); err != nil {
		t.Fatal(err)
	}
	if provider.startCalls != 1 {
		t.Fatal("replay created another hosted session")
	}
	if _, err := service.Start(ctx, scope, "owner-start-stable-key01", "Different Person"); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed identity replay: %v", err)
	}
	record, _ := repo.Get(ctx, scope, value.ID)
	encoded, _ := json.Marshal(record)
	if strings.Contains(strings.ToLower(string(encoded)), "asha") || strings.Contains(string(encoded), "https://") || len(record.NameFingerprint) != 64 {
		t.Fatalf("stored raw identity/provider capability: %s", encoded)
	}
	verifyResult(provider, *now, "Asha Example")
	verified, err := service.Refresh(ctx, scope, value.ID)
	if err != nil || verified.Status != "VERIFIED" || verified.Reference != "attestation-owner-001" || verified.VerifiedUntil == nil || verified.ContinueURL != "" {
		t.Fatalf("verified: %+v %v", verified, err)
	}
	wrong := scope
	wrong.Subject = uuid.NewString()
	if _, err := service.Refresh(ctx, wrong, value.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign owner session read: %v", err)
	}
	provider.mu.Lock()
	provider.result.Status = "REVOKED"
	provider.mu.Unlock()
	revoked, err := service.Refresh(ctx, scope, value.ID)
	if err != nil || revoked.Status != "REVOKED" || revoked.VerifiedUntil != nil || revoked.Reference != "" {
		t.Fatalf("revocation: %+v %v", revoked, err)
	}
}

func TestHostedOwnerRejectsMismatchedAttestations(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*Result)
	}{
		{"tenant", func(value *Result) { value.TenantID = uuid.NewString() }},
		{"subject", func(value *Result) { value.SubjectID = uuid.NewString() }},
		{"country", func(value *Result) { value.Country = "NG" }},
		{"session", func(value *Result) { value.SessionID = uuid.NewString() }},
		{"provider", func(value *Result) { value.ProviderID = "provider_changed" }},
		{"name", func(value *Result) { value.LegalName = "Another Person" }},
		{"unmatched", func(value *Result) { value.NameMatched = false }},
		{"reference", func(value *Result) { value.AttestationReference = "https://public.example/raw-document" }},
		{"expiry", func(value *Result) {
			until := time.Date(2026, 11, 4, 14, 59, 0, 0, time.UTC)
			value.VerifiedUntil = &until
		}},
		{"unbounded validity", func(value *Result) {
			until := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
			value.VerifiedUntil = &until
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			service, repo, provider, now, scope := ownerFixture(t)
			pending, err := service.Start(context.Background(), scope, "owner-attestation-key01", "Asha Example")
			if err != nil {
				t.Fatal(err)
			}
			verifyResult(provider, *now, "Asha Example")
			provider.mu.Lock()
			test.change(&provider.result)
			provider.mu.Unlock()
			before := repo.saves
			if _, err := service.Refresh(context.Background(), scope, pending.ID); !errors.Is(err, ErrUnavailable) {
				t.Fatalf("mismatched attestation accepted: %v", err)
			}
			record, _ := repo.Get(context.Background(), scope, pending.ID)
			if record.Status != "PENDING" || repo.saves != before {
				t.Fatal("untrusted outcome changed authority")
			}
		})
	}
}

func TestHostedOwnerExpiresWithoutProviderAndReconcilesRevocation(t *testing.T) {
	service, _, provider, now, scope := ownerFixture(t)
	pending, err := service.Start(context.Background(), scope, "owner-expiry-command01", "Asha Example")
	if err != nil {
		t.Fatal(err)
	}
	*now = now.Add(31 * time.Minute)
	provider.err = ErrUnavailable
	expired, err := service.Refresh(context.Background(), scope, pending.ID)
	if err != nil || expired.Status != "EXPIRED" {
		t.Fatalf("expired session needed provider: %+v %v", expired, err)
	}
	service, _, provider, now, scope = ownerFixture(t)
	pending, _ = service.Start(context.Background(), scope, "owner-reconcile-key01", "Asha Example")
	verifyResult(provider, *now, "Asha Example")
	if _, err := service.Refresh(context.Background(), scope, pending.ID); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(2 * time.Minute)
	provider.result.Status = "REVOKED"
	if count, err := service.Reconcile(context.Background(), 10); err != nil || count != 1 {
		t.Fatalf("background revocation: %d %v", count, err)
	}
	current, err := service.Current(context.Background(), scope)
	if err != nil || current.Status != "REVOKED" {
		t.Fatalf("background result: %+v %v", current, err)
	}
	disabled, _ := NewService(newMemoryRepository(), nil, time.Now)
	if _, err := disabled.Start(context.Background(), scope, "owner-no-provider-key01", "Asha Example"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("unconfigured provider invented verification: %v", err)
	}
}

func TestOwnerPollingFailureDoesNotStarveOtherSessions(t *testing.T) {
	service, _, provider, now, scope := ownerFixture(t)
	if _, err := service.Start(context.Background(), scope, "owner-fair-reconcile-key01", "Asha Example"); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(2 * time.Minute)
	provider.err = ErrUnavailable
	before := provider.statusCalls
	if count, err := service.Reconcile(context.Background(), 1); !errors.Is(err, ErrUnavailable) || count != 0 {
		t.Fatalf("failed poll: %d %v", count, err)
	}
	if count, err := service.Reconcile(context.Background(), 1); err != nil || count != 0 {
		t.Fatalf("failed row occupied the next worker page: %d %v", count, err)
	}
	if provider.statusCalls != before+1 {
		t.Fatal("failed poll ignored its retry interval")
	}
}
