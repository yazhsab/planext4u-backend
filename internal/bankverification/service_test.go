package bankverification

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

type memoryRepository struct {
	mu     sync.Mutex
	values map[string]Record
}

func (repository *memoryRepository) Ready(context.Context) error { return nil }
func (repository *memoryRepository) Create(_ context.Context, record Record) error {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	if _, exists := repository.values[record.ID]; !exists {
		repository.values[record.ID] = record
	}
	return nil
}
func (repository *memoryRepository) Get(_ context.Context, scope Scope, id string) (Record, error) {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	record, exists := repository.values[id]
	if !exists || record.Scope != scope {
		return Record{}, ErrNotFound
	}
	return record, nil
}
func (repository *memoryRepository) Current(_ context.Context, scope Scope) (Record, error) {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	for _, record := range repository.values {
		if record.Scope == scope {
			return record, nil
		}
	}
	return Record{}, ErrNotFound
}
func (repository *memoryRepository) ByReference(_ context.Context, scope Scope, reference string) (Record, error) {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	for _, record := range repository.values {
		if record.Scope == scope && record.Reference == reference {
			return record, nil
		}
	}
	return Record{}, ErrNotFound
}
func (repository *memoryRepository) Save(_ context.Context, record Record, revision int64) error {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	prior, exists := repository.values[record.ID]
	if !exists || prior.Scope != record.Scope || prior.Revision != revision {
		return ErrConflict
	}
	record.Revision = revision + 1
	repository.values[record.ID] = record
	return nil
}

type fakeProvider struct {
	mu           sync.Mutex
	now          func() time.Time
	values       map[string]Result
	starts       []string
	failStart    bool
	status       string
	wrongBinding bool
	wrongName    bool
}

func (provider *fakeProvider) Start(_ context.Context, id, _, _, name string) (Result, error) {
	provider.mu.Lock()
	defer provider.mu.Unlock()
	provider.starts = append(provider.starts, id)
	result, exists := provider.values[id]
	if !exists {
		result = Result{ProviderID: "provider-" + id, ClientReference: id, Status: "PENDING", ContinueURL: "https://bank.example.test/verify?session=" + id, ExpiresAt: provider.now().Add(10 * time.Minute), HolderName: name, Last4: "1234", IFSC: "HDFC0001234", NameMatched: true}
		provider.values[id] = result
	}
	if provider.failStart {
		return Result{}, errors.New("provider timeout")
	}
	return result, nil
}
func (provider *fakeProvider) Status(_ context.Context, id string) (Result, error) {
	provider.mu.Lock()
	defer provider.mu.Unlock()
	for _, stored := range provider.values {
		if stored.ProviderID == id {
			result := stored
			if provider.status != "" {
				result.Status = provider.status
			}
			if provider.wrongBinding {
				result.ClientReference = "another-owner-session"
			}
			if provider.wrongName {
				result.HolderName = "Another Person"
			}
			return result, nil
		}
	}
	return Result{}, errors.New("missing provider session")
}
func bankFixture(t *testing.T) (*Service, *fakeProvider, *memoryRepository, *time.Time) {
	t.Helper()
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	repository := &memoryRepository{values: map[string]Record{}}
	provider := &fakeProvider{now: func() time.Time { return now }, values: map[string]Result{}}
	service, err := NewService(repository, provider, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	return service, provider, repository, &now
}
func bankScope() Scope {
	return Scope{TenantID: "11111111-1111-4111-8111-111111111111", Country: "IN", Subject: "22222222-2222-4222-8222-222222222222", Role: "VENDOR"}
}

func TestVerifiedBankReferencesAreProviderConfirmedAndScopeBound(t *testing.T) {
	service, provider, _, _ := bankFixture(t)
	ctx := context.Background()
	scope := bankScope()
	pending, err := service.Start(ctx, scope, "bank-start-key-001", "Local Vendor")
	if err != nil || pending.Status != "PENDING" || pending.Account != nil {
		t.Fatalf("pending=%+v err=%v", pending, err)
	}
	record, _ := service.repository.Get(ctx, scope, pending.ID)
	if _, err := service.Resolve(ctx, scope, record.Reference, "Local Vendor"); !errors.Is(err, ErrUnverified) {
		t.Fatalf("pending account accepted: %v", err)
	}
	provider.status = "VERIFIED"
	account, err := service.Resolve(ctx, scope, record.Reference, "Local Vendor")
	if err != nil || account.Last4 != "1234" || account.Reference != record.Reference {
		t.Fatalf("account=%+v err=%v", account, err)
	}
	for _, other := range []Scope{
		{TenantID: "33333333-3333-4333-8333-333333333333", Country: "IN", Subject: scope.Subject, Role: scope.Role},
		{TenantID: scope.TenantID, Country: "IN", Subject: "44444444-4444-4444-8444-444444444444", Role: scope.Role},
		{TenantID: scope.TenantID, Country: "IN", Subject: scope.Subject, Role: "RIDER"},
		{TenantID: scope.TenantID, Country: "NG", Subject: scope.Subject, Role: scope.Role},
	} {
		if _, err := service.Resolve(ctx, other, record.Reference, "Local Vendor"); !errors.Is(err, ErrUnverified) {
			t.Fatalf("cross-scope reference accepted: %v", err)
		}
	}
	if _, err := service.Resolve(ctx, scope, record.Reference, "Another Person"); !errors.Is(err, ErrUnverified) {
		t.Fatalf("name mismatch accepted: %v", err)
	}
	provider.status = "REJECTED"
	if _, err := service.Resolve(ctx, scope, record.Reference, "Local Vendor"); !errors.Is(err, ErrUnverified) {
		t.Fatalf("revoked provider approval accepted: %v", err)
	}
}
func TestHostedVerificationResumesAfterAmbiguousProviderFailure(t *testing.T) {
	service, provider, repository, _ := bankFixture(t)
	ctx := context.Background()
	scope := bankScope()
	provider.failStart = true
	if _, err := service.Start(ctx, scope, "bank-start-retry-001", "Local Vendor"); !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
	provider.failStart = false
	resumed, err := service.Current(ctx, scope)
	if err != nil || resumed.Status != "PENDING" || len(repository.values) != 1 || len(provider.values) != 1 || len(provider.starts) != 2 || provider.starts[0] != provider.starts[1] {
		t.Fatalf("resume=%+v err=%v starts=%v", resumed, err, provider.starts)
	}
	if _, err := service.Start(ctx, scope, "bank-start-retry-001", "Changed Name"); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed idempotent request accepted: %v", err)
	}
}
func TestBankVerificationRejectsForeignAttestationsNameMismatchAndExpiry(t *testing.T) {
	for _, scenario := range []string{"binding", "name", "expired", "unavailable"} {
		t.Run(scenario, func(t *testing.T) {
			service, provider, _, now := bankFixture(t)
			ctx := context.Background()
			scope := bankScope()
			session, err := service.Start(ctx, scope, "bank-start-validation-001", "Local Vendor")
			if err != nil {
				t.Fatal(err)
			}
			provider.status = "VERIFIED"
			switch scenario {
			case "binding":
				provider.wrongBinding = true
			case "name":
				provider.wrongName = true
			case "expired":
				*now = now.Add(11 * time.Minute)
			case "unavailable":
				service.provider = nil
			}
			result, err := service.Refresh(ctx, scope, session.ID)
			if scenario == "name" {
				if err != nil || result.Status != "REJECTED" || result.Account != nil {
					t.Fatalf("result=%+v err=%v", result, err)
				}
			} else if scenario == "expired" {
				if err != nil || result.Status != "EXPIRED" || result.Account != nil {
					t.Fatalf("result=%+v err=%v", result, err)
				}
			} else if !errors.Is(err, ErrUnavailable) {
				t.Fatalf("invalid provider evidence accepted: %+v %v", result, err)
			}
		})
	}
}
