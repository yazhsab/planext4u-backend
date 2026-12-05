package ownerauthority

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
)

type Service struct {
	repository Repository
	provider   Provider
	clock      func() time.Time
}

func NewService(repository Repository, provider Provider, clock func() time.Time) (*Service, error) {
	if repository == nil || clock == nil {
		return nil, ErrInvalid
	}
	return &Service{repository: repository, provider: provider, clock: clock}, nil
}
func (service *Service) Ready(ctx context.Context) error { return service.repository.Ready(ctx) }
func validScope(scope Scope) bool {
	return uuid.Validate(scope.TenantID) == nil && uuid.Validate(scope.Subject) == nil && regexp.MustCompile(`^[A-Z]{2}$`).MatchString(scope.Country)
}
func normalizeName(value string) string {
	return strings.Join(strings.FieldsFunc(strings.ToUpper(value), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }), " ")
}
func fingerprintName(value string) string {
	sum := sha256.Sum256([]byte(normalizeName(value)))
	return hex.EncodeToString(sum[:])
}
func (service *Service) Start(ctx context.Context, scope Scope, key, name string) (Session, error) {
	name = strings.TrimSpace(name)
	if ctx == nil || !validScope(scope) || !regexp.MustCompile(`^[A-Za-z0-9._:-]{16,128}$`).MatchString(key) || utf8.RuneCountInString(name) > 120 || utf8.RuneCountInString(normalizeName(name)) < 2 || strings.ContainsAny(name, "\r\n\x00") {
		return Session{}, ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if service.provider == nil {
		return Session{}, ErrUnavailable
	}
	now := service.clock().UTC()
	id := uuid.NewSHA1(uuid.NameSpaceOID, []byte("hosted-owner-verification:"+scope.TenantID+":"+scope.Country+":"+scope.Subject+":"+key)).String()
	record := Record{Scope: scope, ID: id, NameFingerprint: fingerprintName(name), Status: "CREATING", ExpiresAt: now.Add(30 * time.Minute), CreatedAt: now, UpdatedAt: now, Revision: 1}
	if err := service.repository.Create(ctx, record); err != nil {
		return Session{}, err
	}
	current, err := service.repository.Get(ctx, scope, id)
	if err != nil {
		return Session{}, err
	}
	if current.NameFingerprint != record.NameFingerprint {
		return Session{}, ErrConflict
	}
	if current.Status != "CREATING" {
		return service.Refresh(ctx, scope, id)
	}
	if !current.ExpiresAt.After(now) {
		return service.expireRecord(ctx, current)
	}
	result, err := service.provider.Start(ctx, scope, id, name)
	if err != nil {
		return Session{}, ErrUnavailable
	}
	return service.accept(ctx, current, result)
}
func (service *Service) Current(ctx context.Context, scope Scope) (Session, error) {
	if ctx == nil || !validScope(scope) {
		return Session{}, ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	record, err := service.repository.Current(ctx, scope)
	if err != nil {
		return Session{}, err
	}
	return service.Refresh(ctx, scope, record.ID)
}
func (service *Service) Refresh(ctx context.Context, scope Scope, id string) (Session, error) {
	if ctx == nil || !validScope(scope) || uuid.Validate(id) != nil {
		return Session{}, ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	record, err := service.repository.Get(ctx, scope, id)
	if err != nil {
		return Session{}, err
	}
	now := service.clock().UTC()
	if record.Status == "EXPIRED" || record.Status == "REVOKED" || record.Status == "REJECTED" {
		return session(record), nil
	}
	if (record.Status == "VERIFIED" && (record.VerifiedUntil == nil || !record.VerifiedUntil.After(now))) || (record.Status != "VERIFIED" && !record.ExpiresAt.After(now)) {
		return service.expireRecord(ctx, record)
	}
	if service.provider == nil {
		return Session{}, ErrUnavailable
	}
	// Record the attempt before network I/O so a timed-out provider cannot keep
	// occupying the first worker page after the operation context expires.
	if err := service.repository.Checked(ctx, scope, id, service.clock().UTC()); err != nil {
		return Session{}, err
	}
	result, err := service.provider.Status(ctx, scope, id, record.ProviderID)
	if errors.Is(err, ErrNotFound) && record.Status == "CREATING" {
		return session(record), nil
	}
	if err != nil {
		return Session{}, ErrUnavailable
	}
	return service.accept(ctx, record, result)
}
func (service *Service) accept(ctx context.Context, record Record, result Result) (Session, error) {
	now := service.clock().UTC()
	if result.SessionID != record.ID || result.TenantID != record.Scope.TenantID || result.Country != record.Scope.Country || result.SubjectID != record.Scope.Subject || !regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`).MatchString(result.ProviderID) || (record.ProviderID != "" && record.ProviderID != result.ProviderID) {
		return Session{}, ErrUnavailable
	}
	if result.ExpiresAt.IsZero() || result.ExpiresAt.After(now.Add(24*time.Hour)) {
		return Session{}, ErrUnavailable
	}
	if result.ContinueURL != "" {
		target, err := url.Parse(result.ContinueURL)
		if err != nil || target.Scheme != "https" || target.Host == "" || target.User != nil || target.Fragment != "" || len(result.ContinueURL) > 4096 {
			return Session{}, ErrUnavailable
		}
	}
	switch result.Status {
	case "PENDING":
		if record.Status == "VERIFIED" || !result.ExpiresAt.After(now) || result.VerifiedUntil != nil || result.AttestationReference != "" {
			return Session{}, ErrUnavailable
		}
	case "VERIFIED":
		if !result.NameMatched || fingerprintName(result.LegalName) != record.NameFingerprint || result.VerifiedUntil == nil || !result.VerifiedUntil.After(now) || result.VerifiedUntil.After(now.Add(365*24*time.Hour)) || !regexp.MustCompile(`^[A-Za-z0-9._:-]{8,160}$`).MatchString(result.AttestationReference) {
			return Session{}, ErrUnavailable
		}
	case "REJECTED", "REVOKED", "EXPIRED":
	default:
		return Session{}, ErrUnavailable
	}
	previous := record.Revision
	record.ProviderID, record.Status, record.UpdatedAt = result.ProviderID, result.Status, now
	if result.ExpiresAt.Before(record.ExpiresAt) {
		record.ExpiresAt = result.ExpiresAt
	}
	record.VerifiedUntil = nil
	if result.Status == "VERIFIED" {
		until := result.VerifiedUntil.UTC()
		record.VerifiedUntil = &until
		record.Reference = result.AttestationReference
	}
	if err := service.repository.Save(ctx, record, previous); err != nil {
		if errors.Is(err, ErrConflict) {
			latest, loadErr := service.repository.Get(ctx, record.Scope, record.ID)
			if loadErr != nil {
				return Session{}, loadErr
			}
			// Never return stale verified state after a concurrent revocation.
			if latest.Status != record.Status || latest.ProviderID != record.ProviderID {
				return Session{}, ErrConflict
			}
			record = latest
		} else {
			return Session{}, err
		}
	}
	value := session(record)
	if record.Status == "PENDING" {
		value.ContinueURL = result.ContinueURL
	}
	return value, nil
}
func (service *Service) expireRecord(ctx context.Context, record Record) (Session, error) {
	record.Status, record.UpdatedAt = "EXPIRED", service.clock().UTC()
	record.VerifiedUntil = nil
	if err := service.repository.Save(ctx, record, record.Revision); err != nil {
		return Session{}, err
	}
	return session(record), nil
}
func session(record Record) Session {
	value := Session{ID: record.ID, Status: record.Status, ExpiresAt: record.ExpiresAt, UpdatedAt: record.UpdatedAt}
	if record.Status == "VERIFIED" {
		value.VerifiedUntil = record.VerifiedUntil
		value.Reference = record.Reference
	}
	return value
}
func (service *Service) Expire(ctx context.Context, limit int) (int, error) {
	if ctx == nil || limit < 1 || limit > 1000 {
		return 0, ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return service.repository.Expire(ctx, service.clock().UTC(), limit)
}

// Reconcile observes pending outcomes and subsequent provider revocations even
// when an owner does not reopen the app. Candidates are checked at most once a
// minute and a failed bridge never manufactures a verification outcome.
func (service *Service) Reconcile(ctx context.Context, limit int) (int, error) {
	if ctx == nil || limit < 1 || limit > 100 {
		return 0, ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if service.provider == nil {
		return 0, nil
	}
	records, err := service.repository.Candidates(ctx, service.clock().UTC().Add(-time.Minute), limit)
	if err != nil {
		return 0, err
	}
	count := 0
	var failure error
	for _, record := range records {
		if err := ctx.Err(); err != nil {
			return count, err
		}
		if _, err := service.Refresh(ctx, record.Scope, record.ID); err != nil {
			failure = ErrUnavailable
			continue
		}
		count++
	}
	return count, failure
}
