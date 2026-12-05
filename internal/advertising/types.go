package advertising

import (
	"context"
	"errors"
	"github.com/yazhsab/planext4u-backend/internal/gateway"
	"time"
)

var (
	ErrForbidden   = errors.New("advertising authority required")
	ErrConflict    = errors.New("advertising revision or command conflict")
	ErrNotFound    = errors.New("advertising resource not found")
	ErrUnavailable = errors.New("advertising authority unavailable")
	ErrPending     = errors.New("advertising import pending")
	ErrRateLimited = errors.New("advertising diagnostic rate limited")
)

const PublishPlacement = "PUBLISH_AD_PLACEMENT"

type Scope struct{ TenantID, Country, ApplicationScope, SubjectID, SessionID string }
type Authorization struct{ TenantID, Country, ChangeID, RequestedBy, ApprovedBy, Reason string }
type ImportAuthorization struct{ TenantID, Country, CommandID, RequestedBy string }
type PlacementPolicyInput struct {
	ExpectedRevision                int64  `json:"expected_revision"`
	Platform                        string `json:"platform"`
	ApplicationScope                string `json:"application_scope"`
	Placement                       string `json:"placement"`
	Enabled                         bool   `json:"enabled"`
	PublisherID                     string `json:"publisher_id"`
	AppID                           string `json:"app_id"`
	AdUnitID                        string `json:"ad_unit_id"`
	Format                          string `json:"format"`
	Currency                        string `json:"currency"`
	ReportingTimeZone               string `json:"reporting_time_zone"`
	AdvertisingConsentPolicyVersion string `json:"advertising_consent_policy_version"`
	AnalyticsConsentPolicyVersion   string `json:"analytics_consent_policy_version"`
	DiagnosticDailyLimit            int64  `json:"diagnostic_daily_limit"`
	DiagnosticRetentionDays         int    `json:"diagnostic_retention_days"`
}
type PlacementPolicy struct {
	ID        string               `json:"id"`
	TenantID  string               `json:"tenant_id"`
	Country   string               `json:"country"`
	Revision  int64                `json:"revision"`
	Terms     PlacementPolicyInput `json:"terms"`
	CreatedAt time.Time            `json:"created_at"`
}
type PlacementVerification struct {
	PublisherID       string `json:"publisher_id"`
	AppID             string `json:"app_id"`
	AdUnitID          string `json:"ad_unit_id"`
	Platform          string `json:"platform"`
	Format            string `json:"format"`
	Currency          string `json:"currency"`
	ReportingTimeZone string `json:"reporting_time_zone"`
	EvidenceSHA256    string `json:"evidence_sha256"`
}
type ReportProvider interface {
	Report(context.Context, ReportRequest) (ProviderReport, error)
}
type PlacementVerifier interface {
	VerifyPlacement(context.Context, PlacementPolicyInput) (PlacementVerification, error)
}
type Options struct {
	Provider          ReportProvider
	AdmissionKey      []byte
	DiagnosticLimiter gateway.Limiter
}
type Placement struct {
	ValidUntil                        *time.Time `json:"valid_until,omitempty"`
	Enabled                           bool       `json:"enabled"`
	Reason                            string     `json:"reason"`
	PolicyID                          string     `json:"policy_id,omitempty"`
	Revision                          int64      `json:"revision,omitempty"`
	ApplicationScope                  string     `json:"application_scope"`
	Platform                          string     `json:"platform"`
	Placement                         string     `json:"placement"`
	AppID                             string     `json:"app_id,omitempty"`
	AdUnitID                          string     `json:"ad_unit_id,omitempty"`
	Format                            string     `json:"format,omitempty"`
	RequiredAdvertisingConsentVersion string     `json:"required_advertising_consent_version,omitempty"`
	DiagnosticsAllowed                bool       `json:"diagnostics_allowed"`
	AdmissionToken                    string     `json:"admission_token,omitempty"`
	AdmissionExpiresAt                *time.Time `json:"admission_expires_at,omitempty"`
	Personalized                      bool       `json:"personalized"`
}
type DiagnosticInput struct {
	AdmissionToken string `json:"admission_token"`
	EventKind      string `json:"event_kind"`
}
type DiagnosticReceipt struct {
	Recorded    bool   `json:"recorded"`
	Replay      bool   `json:"replay"`
	ObservedDay string `json:"observed_day"`
	Basis       string `json:"basis"`
}
type ImportInput struct {
	PolicyID         string `json:"policy_id"`
	ExpectedRevision int64  `json:"expected_revision"`
	StartDate        string `json:"start_date"`
	EndDate          string `json:"end_date"`
}
type ReportBatch struct {
	ID             string `json:"id"`
	PolicyID       string `json:"policy_id"`
	PolicyRevision int64  `json:"policy_revision"`
	ProviderReport
	RetrievedAt       time.Time          `json:"retrieved_at"`
	SupersedesBatchID string             `json:"supersedes_batch_id,omitempty"`
	Performance       *ReportPerformance `json:"performance,omitempty"`
}
type PolicyStatus struct {
	Policy                PlacementPolicy `json:"policy"`
	VerificationState     string          `json:"verification_state"`
	VerifiedAt            *time.Time      `json:"verified_at,omitempty"`
	VerificationExpiresAt *time.Time      `json:"verification_expires_at,omitempty"`
	LastError             string          `json:"last_error,omitempty"`
}
type DiagnosticSummary struct {
	PolicyID       string `json:"policy_id"`
	PolicyRevision int64  `json:"policy_revision"`
	Day            string `json:"day"`
	EventKind      string `json:"event_kind"`
	Count          int64  `json:"count"`
	Basis          string `json:"basis"`
}
type ImportStatus struct {
	CommandID      string    `json:"command_id"`
	PolicyID       string    `json:"policy_id"`
	PolicyRevision int64     `json:"policy_revision"`
	State          string    `json:"state"`
	LastError      string    `json:"last_error,omitempty"`
	BatchID        string    `json:"batch_id,omitempty"`
	UpdatedAt      time.Time `json:"updated_at"`
}
type Workspace struct {
	ReportState           string              `json:"report_state"`
	PoliciesTruncated     bool                `json:"policies_truncated"`
	ReportsTruncated      bool                `json:"reports_truncated"`
	ImportsTruncated      bool                `json:"imports_truncated"`
	DiagnosticsTruncated  bool                `json:"diagnostics_truncated"`
	ProviderConfigured    bool                `json:"provider_configured"`
	DiagnosticsConfigured bool                `json:"diagnostics_configured"`
	Policies              []PolicyStatus      `json:"policies"`
	Reports               []ReportBatch       `json:"reports"`
	Imports               []ImportStatus      `json:"imports"`
	Diagnostics           []DiagnosticSummary `json:"diagnostics"`
	ReportsBasis          string              `json:"reports_basis"`
	RecognizedRevenue     bool                `json:"recognized_revenue"`
}
