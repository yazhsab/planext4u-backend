package franchise

import (
	"errors"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/financial"
)

var (
	ErrInvalid    = errors.New("invalid franchise command")
	ErrConflict   = errors.New("franchise state conflict")
	ErrForbidden  = errors.New("franchise authority required")
	ErrIncomplete = errors.New("completed orders or verified financial inputs are incomplete")
)

const (
	PublishRules        = "PUBLISH_FINANCIAL_RULES"
	CreateCenter        = "CREATE_CENTER"
	UpdateRadius        = "UPDATE_CENTER_RADIUS"
	GrantLicense        = "GRANT_LICENSE"
	RevokeLicense       = "REVOKE_LICENSE"
	RecordProfit        = "RECORD_PROFIT"
	AmendProfit         = "AMEND_PROFIT"
	PostDistribution    = "POST_DISTRIBUTION"
	ReverseDistribution = "REVERSE_DISTRIBUTION"
)

type Authorization struct {
	TenantID    string
	Country     string
	ChangeID    string
	RequestedBy string
	ApprovedBy  string
	Reason      string
}
type Center struct {
	Revision     int64    `json:"revision"`
	ID           string   `json:"id"`
	Tier         string   `json:"tier"`
	ParentID     string   `json:"parent_id,omitempty"`
	Name         string   `json:"name"`
	PostalCodes  []string `json:"postal_codes"`
	RadiusMeters int64    `json:"radius_meters"`
}
type License struct {
	ID                    string     `json:"id"`
	CenterID              string     `json:"center_id"`
	HolderID              string     `json:"holder_id"`
	ValidFrom             time.Time  `json:"valid_from"`
	ValidUntil            *time.Time `json:"valid_until,omitempty"`
	VerificationReference string     `json:"verification_reference"`
}
type Costs struct {
	COGSMinor              int64 `json:"cogs_minor"`
	SupplierPayablesMinor  int64 `json:"supplier_payables_minor"`
	OperatingExpensesMinor int64 `json:"operating_expenses_minor"`
	DeliverySubsidiesMinor int64 `json:"delivery_subsidies_minor"`
	TaxesMinor             int64 `json:"taxes_minor"`
}

func (c Costs) Input(revenue int64) financial.ProfitInput {
	return financial.ProfitInput{RevenueMinor: revenue, COGSMinor: c.COGSMinor, SupplierPayablesMinor: c.SupplierPayablesMinor, OperatingExpensesMinor: c.OperatingExpensesMinor, DeliverySubsidiesMinor: c.DeliverySubsidiesMinor, TaxesMinor: c.TaxesMinor}
}

type ProfitRecord struct {
	SourceKind        string `json:"source_kind,omitempty"`
	SourceID          string `json:"source_id,omitempty"`
	OrderID           string `json:"order_id,omitempty"`
	MicroCenterID     string `json:"micro_center_id"`
	Costs             Costs  `json:"costs"`
	EvidenceReference string `json:"evidence_reference"`
}
type SourceReference struct {
	SourceKind string `json:"source_kind"`
	SourceID   string `json:"source_id"`
}
type CostAmendment struct {
	ProfitRecord
	ExpectedRevision int64 `json:"expected_revision"`
}
type CostRecord struct {
	ProfitRecord
	Revision     int64     `json:"revision"`
	RevenueMinor int64     `json:"revenue_minor"`
	Currency     string    `json:"currency"`
	RecognizedAt time.Time `json:"recognized_at"`
}
type Period struct {
	StartsAt      time.Time `json:"starts_at"`
	EndsAt        time.Time `json:"ends_at"`
	PolicyVersion string    `json:"policy_version"`
}
type CenterPool struct {
	CenterID       string         `json:"center_id"`
	NetProfitMinor int64          `json:"net_profit_minor"`
	Pool           financial.Pool `json:"pool"`
}
type Statement struct {
	RequiresReconciliation bool              `json:"requires_reconciliation"`
	ID                     string            `json:"id"`
	State                  string            `json:"state"`
	Currency               string            `json:"currency"`
	Period                 Period            `json:"period"`
	SourceOrderCount       int               `json:"source_order_count"`
	SourceOrderIDs         []string          `json:"source_order_ids"`
	SourceCount            int               `json:"source_count"`
	SourceReferences       []SourceReference `json:"source_references"`
	NetProfitMinor         int64             `json:"net_profit_minor"`
	PlatformRetainedMinor  int64             `json:"platform_retained_minor"`
	Pools                  []CenterPool      `json:"pools"`
}
type Entry struct {
	ID          string    `json:"id"`
	BatchID     string    `json:"batch_id"`
	CenterID    string    `json:"center_id"`
	HolderID    string    `json:"holder_id"`
	AmountMinor int64     `json:"amount_minor"`
	Currency    string    `json:"currency"`
	Kind        string    `json:"kind"`
	CreatedAt   time.Time `json:"created_at"`
}
type Workspace struct {
	Licenses      []License    `json:"licenses"`
	Costs         []CostRecord `json:"costs"`
	Centers       []Center     `json:"centers"`
	Statements    []Statement  `json:"statements"`
	Entries       []Entry      `json:"entries"`
	PolicyVersion string       `json:"policy_version"`
}
