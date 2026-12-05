package franchise

import "time"

const (
	ApproveRetainedCosts = "APPROVE_RETAINED_RETURN_COSTS"
	RevokeRetainedCosts  = "REVOKE_RETAINED_RETURN_COSTS"
	retainedVersion      = "retained-catalog-v1"
)

// ExplicitRetainedCosts requires each independently assessed absolute input,
// including an explicit zero. Missing inputs must never become zero by decoding.
type ExplicitRetainedCosts struct {
	COGSMinor              *int64 `json:"cogs_minor"`
	SupplierPayablesMinor  *int64 `json:"supplier_payables_minor"`
	OperatingExpensesMinor *int64 `json:"operating_expenses_minor"`
	DeliverySubsidiesMinor *int64 `json:"delivery_subsidies_minor"`
	TaxesMinor             *int64 `json:"taxes_minor"`
}

func (v ExplicitRetainedCosts) values() (Costs, bool) {
	if v.COGSMinor == nil || v.SupplierPayablesMinor == nil || v.OperatingExpensesMinor == nil || v.DeliverySubsidiesMinor == nil || v.TaxesMinor == nil {
		return Costs{}, false
	}
	return Costs{*v.COGSMinor, *v.SupplierPayablesMinor, *v.OperatingExpensesMinor, *v.DeliverySubsidiesMinor, *v.TaxesMinor}, true
}

type RetainedCostApproval struct {
	SourceID             string                `json:"source_id"`
	ExpectedRevision     int64                 `json:"expected_revision"`
	ExpectedCostRevision int64                 `json:"expected_cost_revision"`
	ReturnFingerprint    string                `json:"return_fingerprint"`
	Costs                ExplicitRetainedCosts `json:"costs"`
	EvidenceReference    string                `json:"evidence_reference"`
}

type RetainedCostRevocation struct {
	SourceID         string `json:"source_id"`
	ExpectedRevision int64  `json:"expected_revision"`
}

type RetainedReturnPreview struct {
	SourceID             string `json:"source_id"`
	Currency             string `json:"currency"`
	OriginalRevenueMinor int64  `json:"original_revenue_minor"`
	ReturnedMinor        int64  `json:"returned_minor"`
	RetainedRevenueMinor int64  `json:"retained_revenue_minor"`
	ReturnCount          int    `json:"return_count"`
	ReturnFingerprint    string `json:"return_fingerprint"`
	CostRevision         int64  `json:"cost_revision"`
	AuthorityRevision    int64  `json:"authority_revision"`
	AuthorityActive      bool   `json:"authority_active"`
}

type RetainedReturnJob struct {
	AuthorityID        string     `json:"authority_id"`
	SourceID           string     `json:"source_id"`
	State              string     `json:"state"`
	Attempts           int        `json:"attempts"`
	LastError          string     `json:"last_error,omitempty"`
	PreviousBatchID    string     `json:"previous_batch_id,omitempty"`
	ReplacementBatchID string     `json:"replacement_batch_id,omitempty"`
	AppliedAt          *time.Time `json:"applied_at,omitempty"`
}
