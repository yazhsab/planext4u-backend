package qcommercedispatch

import (
	"context"
	"errors"
	"time"
)

var (
	ErrInvalid     = errors.New("invalid automatic q-commerce dispatch request")
	ErrForbidden   = errors.New("automatic q-commerce dispatch authority denied")
	ErrConflict    = errors.New("automatic q-commerce dispatch revision conflict")
	ErrUnavailable = errors.New("automatic q-commerce dispatch setup is unavailable")
	ErrNotFound    = errors.New("automatic q-commerce task was not found")
	ErrCodeExpired = errors.New("delivery code expired or locked; customer must request a new code")
)

const SetPolicy = "SET_QCOMMERCE_DISPATCH_POLICY"

type Authorization struct{ ChangeID, TenantID, Country, RequestedBy, ApprovedBy, Reason string }
type Policy struct {
	ID                  string `json:"id"`
	Revision            int64  `json:"revision"`
	Currency            string `json:"currency"`
	Enabled             bool   `json:"enabled"`
	BaseEarningMinor    int64  `json:"base_earning_minor"`
	PerKMMinor          int64  `json:"per_km_minor"`
	MaximumEarningMinor int64  `json:"maximum_earning_minor"`
	OTPTTLSeconds       int64  `json:"otp_ttl_seconds"`
}
type PolicyInput struct {
	ExpectedRevision    int64  `json:"expected_revision"`
	Currency            string `json:"currency"`
	Enabled             bool   `json:"enabled"`
	BaseEarningMinor    int64  `json:"base_earning_minor"`
	PerKMMinor          int64  `json:"per_km_minor"`
	MaximumEarningMinor int64  `json:"maximum_earning_minor"`
	OTPTTLSeconds       int64  `json:"otp_ttl_seconds"`
}
type CustomerScope struct{ TenantID, Country, CustomerID string }
type Code struct {
	State     string    `json:"state"`
	Revision  int64     `json:"revision"`
	TaskID    string    `json:"task_id"`
	OrderID   string    `json:"order_id"`
	Code      string    `json:"code,omitempty"`
	ExpiresAt time.Time `json:"expires_at"`
}
type CodeStatus struct {
	TaskID    string    `json:"task_id"`
	Revision  int64     `json:"revision"`
	ExpiresAt time.Time `json:"expires_at"`
}
type CustomerOTPNotification struct {
	ID         string    `json:"id"`
	TenantID   string    `json:"tenant_id"`
	Country    string    `json:"country"`
	CustomerID string    `json:"customer_id"`
	TaskID     string    `json:"task_id"`
	OrderID    string    `json:"order_id"`
	Revision   int64     `json:"revision"`
	ExpiresAt  time.Time `json:"expires_at"`
}

// Channels receive a code-ready notice/deep link only. Plaintext is returned
// exclusively by the authenticated customer's no-store read endpoint.
type CustomerOTPSink interface {
	SendCustomerDeliveryOTP(context.Context, CustomerOTPNotification) error
}
type CustomerChannelReadiness interface {
	QCommerceChannelAvailable(context.Context, string, string) error
}
type Options struct {
	Keys         map[string][]byte
	CurrentKeyID string
	CustomerSink CustomerOTPSink
}
type Job struct {
	ID          string    `json:"id"`
	OrderID     string    `json:"order_id"`
	ShipmentID  string    `json:"shipment_id,omitempty"`
	TaskID      string    `json:"task_id,omitempty"`
	State       string    `json:"state"`
	SetupReason string    `json:"setup_reason,omitempty"`
	Attempts    int       `json:"attempts"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}
type Workspace struct {
	Country  string   `json:"country"`
	Policies []Policy `json:"policies"`
	Jobs     []Job    `json:"jobs"`
	HasMore  bool     `json:"has_more"`
}
