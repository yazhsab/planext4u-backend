// Package supplierterms freezes governed supplier payable terms when the
// customer authorizes a new food purchase or service booking.
package supplierterms

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

var (
	ErrInvalid     = errors.New("invalid supplier settlement terms")
	ErrForbidden   = errors.New("supplier policy authority denied")
	ErrConflict    = errors.New("supplier policy revision conflict")
	ErrUnavailable = errors.New("governed supplier settlement terms are unavailable")
)

const PublishPolicy = "PUBLISH_SUPPLIER_SETTLEMENT_POLICY"
const FinancialVersion = "prd-finance-v1"
const NoSupplierWithholding = "PRD_NO_SUPPLIER_WITHHOLDING"

type Authorization struct{ ChangeID, TenantID, Country, RequestedBy, ApprovedBy, Reason string }
type TierRate struct {
	Tier                        string `json:"tier"`
	CommissionBasisPoints       int64  `json:"commission_basis_points"`
	WalletRedemptionBasisPoints *int64 `json:"wallet_redemption_basis_points,omitempty"`
}
type PolicyInput struct {
	ExpectedRevision int64      `json:"expected_revision"`
	Version          string     `json:"version"`
	SourceKind       string     `json:"source_kind"`
	Currency         string     `json:"currency"`
	GrossBasis       string     `json:"gross_basis"`
	TaxTreatment     string     `json:"tax_treatment"`
	TierRates        []TierRate `json:"tier_rates"`
	Active           bool       `json:"active"`
}
type Policy struct {
	ID       string `json:"id"`
	Revision int64  `json:"revision"`
	PolicyInput
	PublishedAt time.Time `json:"published_at"`
	ChangeID    string    `json:"change_id"`
}
type Request struct {
	TenantID, Country, CustomerID, SourceKind, SourceID, PayeeID, Currency string
	GrossMinor                                                             int64
}
type Snapshot struct {
	Version                     string          `json:"version"`
	TenantID                    string          `json:"tenant_id"`
	Country                     string          `json:"country"`
	CustomerID                  string          `json:"customer_id"`
	SourceKind                  string          `json:"source_kind"`
	SourceID                    string          `json:"source_id"`
	PayeeID                     string          `json:"payee_id"`
	Tier                        string          `json:"tier"`
	ApplicationRevision         int64           `json:"application_revision"`
	VendorReachRevision         int64           `json:"vendor_reach_revision"`
	VendorAuthority             json.RawMessage `json:"vendor_authority"`
	Policy                      Policy          `json:"policy"`
	CommissionBasisPoints       int64           `json:"commission_basis_points"`
	WalletRedemptionBasisPoints *int64          `json:"wallet_redemption_basis_points,omitempty"`
	GrossMinor                  int64           `json:"gross_minor"`
	CommissionMinor             int64           `json:"commission_minor"`
	TaxMinor                    int64           `json:"tax_minor"`
	NetMinor                    int64           `json:"net_minor"`
	Currency                    string          `json:"currency"`
	Fingerprint                 string          `json:"fingerprint"`
}
type Authorizer interface {
	AuthorizeInTransaction(context.Context, pgx.Tx, Request) (Snapshot, error)
}

type Workspace struct {
	Country            string    `json:"country"`
	Policies           []Policy  `json:"policies"`
	UnavailableSources []string  `json:"unavailable_sources"`
	SnapshotAt         time.Time `json:"snapshot_at"`
}
