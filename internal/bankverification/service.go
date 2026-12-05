package bankverification

import (
	"context"
	"errors"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

var destinationReferencePattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{8,160}$`)

type Service struct {
	repository           Repository
	provider             Provider
	clock                func() time.Time
	franchiseEligibility FranchiseEligibility
}

func NewService(repository Repository, provider Provider, clock func() time.Time) (*Service, error) {
	if repository == nil || clock == nil {
		return nil, ErrInvalid
	}
	return &Service{repository: repository, provider: provider, clock: clock}, nil
}
func NewServiceWithFranchiseEligibility(repository Repository, provider Provider, eligibility FranchiseEligibility, clock func() time.Time) (*Service, error) {
	if eligibility == nil {
		return nil, ErrInvalid
	}
	service, err := NewService(repository, provider, clock)
	if err != nil {
		return nil, err
	}
	service.franchiseEligibility = eligibility
	return service, nil
}
func (service *Service) Ready(ctx context.Context) error { return service.repository.Ready(ctx) }
func validScope(scope Scope) bool {
	return uuid.Validate(scope.TenantID) == nil && uuid.Validate(scope.Subject) == nil && scope.Country == "IN" && (scope.Role == "VENDOR" || scope.Role == "RIDER" || scope.Role == "FRANCHISE")
}
func (service *Service) authorizeScope(ctx context.Context, scope Scope) error {
	if !validScope(scope) {
		return ErrInvalid
	}
	if scope.Role != "FRANCHISE" {
		return nil
	}
	if service.franchiseEligibility == nil {
		return ErrForbidden
	}
	eligible, err := service.franchiseEligibility.EligibleFranchiseHolder(ctx, scope)
	if err != nil {
		return ErrUnavailable
	}
	if !eligible {
		return ErrForbidden
	}
	return nil
}
func (service *Service) Start(ctx context.Context, scope Scope, key, name string) (Session, error) {
	if err := service.authorizeScope(ctx, scope); err != nil {
		return Session{}, err
	}
	name = strings.TrimSpace(name)
	if !validScope(scope) || !regexp.MustCompile(`^[A-Za-z0-9._:-]{8,128}$`).MatchString(key) || utf8.RuneCountInString(name) > 120 || len(NormalizeName(name)) < 2 {
		return Session{}, ErrInvalid
	}
	if service.provider == nil {
		return Session{}, ErrUnavailable
	}
	id := uuid.NewSHA1(uuid.NameSpaceOID, []byte("bank-verification:"+scope.TenantID+":"+scope.Country+":"+scope.Subject+":"+scope.Role+":"+key)).String()
	now := service.clock().UTC()
	record := Record{Scope: scope, ID: id, Reference: "bankref_" + strings.ReplaceAll(id, "-", ""), ExpectedName: name, Status: "CREATING", ExpiresAt: now.Add(30 * time.Minute), UpdatedAt: now, Revision: 1}
	if err := service.repository.Create(ctx, record); err != nil {
		return Session{}, err
	}
	record, err := service.repository.Get(ctx, scope, id)
	if err != nil {
		return Session{}, err
	}
	if NormalizeName(record.ExpectedName) != NormalizeName(name) {
		return Session{}, ErrConflict
	}
	if record.Status == "CREATING" {
		return service.activate(ctx, record)
	}

	return service.Refresh(ctx, scope, id)
}
func (service *Service) Current(ctx context.Context, scope Scope) (Session, error) {
	if err := service.authorizeScope(ctx, scope); err != nil {
		return Session{}, err
	}
	if !validScope(scope) {
		return Session{}, ErrInvalid
	}
	record, err := service.repository.Current(ctx, scope)
	if err != nil {
		return Session{}, err
	}
	if record.Status == "CREATING" {
		return service.activate(ctx, record)
	}
	return service.Refresh(ctx, scope, record.ID)
}
func (service *Service) Refresh(ctx context.Context, scope Scope, id string) (Session, error) {
	if err := service.authorizeScope(ctx, scope); err != nil {
		return Session{}, err
	}
	if !validScope(scope) || uuid.Validate(id) != nil {
		return Session{}, ErrInvalid
	}
	record, err := service.repository.Get(ctx, scope, id)
	if err != nil {
		return Session{}, err
	}
	if record.Status == "CREATING" {
		return service.activate(ctx, record)
	}
	if record.Status == "EXPIRED" || record.Status == "REJECTED" {
		return session(record), nil
	}
	if record.Status != "VERIFIED" && !service.clock().UTC().Before(record.ExpiresAt) {
		record.Status = "EXPIRED"
		if err := service.repository.Save(ctx, record, record.Revision); err != nil {
			return Session{}, err
		}
		return session(record), nil
	}
	if service.provider == nil {
		return Session{}, ErrUnavailable
	}
	result, err := service.provider.Status(ctx, record.ProviderID)
	if err != nil {
		return Session{}, ErrUnavailable
	}
	return service.accept(ctx, record, result)
}
func (service *Service) Resolve(ctx context.Context, scope Scope, reference, name string) (Account, error) {
	if !validScope(scope) || !regexp.MustCompile(`^bankref_[a-f0-9]{32}$`).MatchString(reference) {
		return Account{}, ErrUnverified
	}
	if err := service.authorizeScope(ctx, scope); err != nil {
		return Account{}, err
	}
	record, err := service.repository.ByReference(ctx, scope, reference)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return Account{}, ErrUnverified
		}
		return Account{}, err
	}
	if NormalizeName(record.ExpectedName) != NormalizeName(name) {
		return Account{}, ErrUnverified
	}
	verified, err := service.Refresh(ctx, scope, record.ID)
	if err != nil {
		return Account{}, err
	}
	if verified.Status != "VERIFIED" || verified.Account == nil || NormalizeName(verified.Account.HolderName) != NormalizeName(name) {
		return Account{}, ErrUnverified
	}
	return *verified.Account, nil
}
func (service *Service) accept(ctx context.Context, record Record, result Result) (Session, error) {
	if result.ClientReference != record.ID || !regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`).MatchString(result.ProviderID) || (record.ProviderID != "" && record.ProviderID != result.ProviderID) {
		return Session{}, ErrUnavailable
	}
	if result.ContinueURL != "" {
		hosted, err := url.Parse(result.ContinueURL)
		if err != nil || hosted.Scheme != "https" || hosted.Host == "" || hosted.User != nil || hosted.Fragment != "" {
			return Session{}, ErrUnavailable
		}
	}
	if result.Status != "PENDING" && result.Status != "VERIFIED" && result.Status != "REJECTED" {
		return Session{}, ErrUnavailable
	}
	if record.Status == "VERIFIED" && result.Status == "PENDING" {
		return Session{}, ErrUnavailable
	}
	if result.ExpiresAt.IsZero() || result.ExpiresAt.After(service.clock().UTC().Add(24*time.Hour)) {
		return Session{}, ErrUnavailable
	}
	if result.Status == "PENDING" && (!service.clock().UTC().Before(result.ExpiresAt) || result.ContinueURL == "") {
		return Session{}, ErrUnavailable
	}
	if result.Status == "VERIFIED" {
		destination := result.DestinationReference
		if (destination != "" || record.Scope.Role == "FRANCHISE") && !destinationReferencePattern.MatchString(destination) {
			return Session{}, ErrUnavailable
		}
		if record.DestinationReference != "" && destination != record.DestinationReference {
			return Session{}, ErrUnavailable
		}
	}
	record.ProviderID, record.Status, record.ExpiresAt = result.ProviderID, result.Status, result.ExpiresAt
	record.DestinationReference = ""
	record.vendorReplacementEvidence = nil
	record.UpdatedAt = service.clock().UTC()
	var account *Account
	if result.Status == "VERIFIED" {
		if !result.NameMatched || utf8.RuneCountInString(result.HolderName) > 120 || NormalizeName(result.HolderName) != NormalizeName(record.ExpectedName) || !regexp.MustCompile(`^[0-9]{4}$`).MatchString(result.Last4) || !regexp.MustCompile(`^[A-Z]{4}0[A-Z0-9]{6}$`).MatchString(result.IFSC) {
			record.Status = "REJECTED"
		} else {
			account = &Account{Reference: record.Reference, HolderName: result.HolderName, Last4: result.Last4, IFSC: result.IFSC}
			record.DestinationReference = result.DestinationReference
			if record.Scope.Role == "VENDOR" && record.DestinationReference != "" {
				record.vendorReplacementEvidence = account
			}
		}
	}
	if err := service.repository.Save(ctx, record, record.Revision); err != nil {
		return Session{}, err
	}
	response := session(record)
	response.Account = account
	if response.Status == "PENDING" {
		response.ContinueURL = result.ContinueURL
	}
	return response, nil
}
func session(record Record) Session {
	return Session{ID: record.ID, Status: record.Status, ExpiresAt: record.ExpiresAt, ExpectedHolderName: record.ExpectedName}
}

func (service *Service) activate(ctx context.Context, record Record) (Session, error) {
	if !service.clock().UTC().Before(record.ExpiresAt) {
		record.Status = "EXPIRED"
		if err := service.repository.Save(ctx, record, record.Revision); err != nil {
			return Session{}, err
		}
		return session(record), nil
	}
	if service.provider == nil {
		return Session{}, ErrUnavailable
	}
	result, err := service.provider.Start(ctx, record.ID, record.Scope.Country, record.Scope.Role, record.ExpectedName)
	if err != nil {
		return Session{}, ErrUnavailable
	}
	return service.accept(ctx, record, result)
}
