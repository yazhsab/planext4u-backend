package adminshell

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/adreconciliation"
)

type advertisingFeeTaxReader interface {
	ListFeeTax(context.Context, adreconciliation.FeeTaxHistoryRequest, adreconciliation.Guard) (adreconciliation.FeeTaxHistory, error)
	ListFeeTaxCharges(context.Context, string, string, string, adreconciliation.Guard) ([]adreconciliation.FeeTaxChargeSummary, error)
}
type advertisingFeeTaxView struct {
	ChangeID                string    `json:"change_id"`
	OriginalChangeID        string    `json:"original_change_id"`
	Revision                int64     `json:"revision"`
	Provider                string    `json:"provider"`
	Currency                string    `json:"currency"`
	PolicyID                string    `json:"policy_id"`
	RecognitionBasis        string    `json:"recognition_basis"`
	GrossAmountMinor        string    `json:"gross_amount_minor"`
	CashAmountMinor         string    `json:"cash_amount_minor"`
	OriginalAccountingMinor string    `json:"original_accounting_minor"`
	FeeExpenseMinor         string    `json:"fee_expense_minor"`
	TaxExpenseMinor         string    `json:"tax_expense_minor"`
	TaxReceivableMinor      string    `json:"tax_receivable_minor"`
	StatementFinalizedAt    time.Time `json:"statement_finalized_at"`
	ConfirmedAt             time.Time `json:"confirmed_at"`
	RecordedAt              time.Time `json:"recorded_at"`
}

func (h *Handler) advertisingFeeTax(reader advertisingFeeTaxReader, binding adminops.AdvertisingCashScopeLookup, authority advertisingCashReadAuthorizer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		session, capabilities, ok := h.authorize(w, r, adminops.CapabilityPolicy)
		if !ok {
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		query, err := url.ParseQuery(r.URL.RawQuery)
		original, before := query.Get("original_change_id"), query.Get("before_change_id")
		if err != nil || len(query["original_change_id"]) != 1 || !adreconciliation.ValidChangeID(original) || len(query) > 2 || len(query) == 2 && (len(query["before_change_id"]) != 1 || !adreconciliation.ValidChangeID(before)) {
			writeAdvertisingCashReadError(w, r, adreconciliation.ErrInvalid)
			return
		}
		p := operationPrincipal(session.Principal, capabilities)
		history, err := reader.ListFeeTax(r.Context(), adreconciliation.FeeTaxHistoryRequest{TenantID: p.TenantID, CountryCode: p.Country, OriginalChangeID: original, BeforeChangeID: before, Limit: advertisingCashPageSize + 1}, func(ctx context.Context, tx pgx.Tx) error { return authority.AuthorizeAdCashRead(ctx, tx, p) })
		if err != nil {
			writeAdvertisingCashReadError(w, r, err)
			return
		}
		page := struct {
			Configured      bool                    `json:"configured"`
			CurrentRevision int64                   `json:"current_revision"`
			CurrentChangeID string                  `json:"current_change_id,omitempty"`
			Items           []advertisingFeeTaxView `json:"items"`
			Next            string                  `json:"next_before_change_id,omitempty"`
		}{CurrentRevision: history.CurrentRevision, CurrentChangeID: history.CurrentChangeID, Items: []advertisingFeeTaxView{}}
		if binding != nil {
			b, found := binding(p.TenantID, p.Country)
			page.Configured = found && b.FeeTaxEnabled
		}
		if len(history.Items) > advertisingCashPageSize {
			history.Items = history.Items[:advertisingCashPageSize]
			page.Next = history.Items[len(history.Items)-1].ChangeID
		}
		for _, v := range history.Items {
			page.Items = append(page.Items, advertisingFeeTaxView{v.ChangeID, v.OriginalChangeID, v.Revision, v.Provider, v.Currency, v.PolicyID, v.RecognitionBasis, strconv.FormatInt(v.GrossAmountMinor, 10), strconv.FormatInt(v.CashAmountMinor, 10), strconv.FormatInt(v.OriginalAccountingMinor, 10), strconv.FormatInt(v.FeeExpenseMinor, 10), strconv.FormatInt(v.TaxExpenseMinor, 10), strconv.FormatInt(v.TaxReceivableMinor, 10), v.StatementFinalizedAt, v.ConfirmedAt, v.RecordedAt})
		}
		writeJSON(w, 200, page)
	}
}

func (h *Handler) advertisingFeeTaxCharges(reader advertisingFeeTaxReader, authority advertisingCashReadAuthorizer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		session, capabilities, ok := h.authorize(w, r, adminops.CapabilityPolicy)
		if !ok {
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		changeID := r.PathValue("change_id")
		if r.URL.RawQuery != "" || !adreconciliation.ValidChangeID(changeID) {
			writeAdvertisingCashReadError(w, r, adreconciliation.ErrInvalid)
			return
		}
		p := operationPrincipal(session.Principal, capabilities)
		items, err := reader.ListFeeTaxCharges(r.Context(), p.TenantID, p.Country, changeID, func(ctx context.Context, tx pgx.Tx) error { return authority.AuthorizeAdCashRead(ctx, tx, p) })
		if err != nil {
			writeAdvertisingCashReadError(w, r, err)
			return
		}
		type chargeView struct {
			ID              string    `json:"id"`
			Kind            string    `json:"kind"`
			Treatment       string    `json:"treatment"`
			TaxJurisdiction string    `json:"tax_jurisdiction,omitempty"`
			DocumentID      string    `json:"document_id"`
			AmountMinor     string    `json:"amount_minor"`
			AssessedAt      time.Time `json:"assessed_at"`
		}
		page := struct {
			ChangeID string       `json:"change_id"`
			Items    []chargeView `json:"items"`
		}{ChangeID: changeID, Items: []chargeView{}}
		for _, v := range items {
			page.Items = append(page.Items, chargeView{v.ID, v.Kind, v.Treatment, v.TaxJurisdiction, v.DocumentID, strconv.FormatInt(v.AmountMinor, 10), v.AssessedAt})
		}
		writeJSON(w, 200, page)
	}
}
