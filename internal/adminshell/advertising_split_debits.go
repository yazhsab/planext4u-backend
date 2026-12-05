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

type advertisingSplitDebitReader interface {
	ListSplitCreditAdjustments(context.Context, adreconciliation.SplitDebitHistoryRequest, adreconciliation.Guard) ([]adreconciliation.SplitCreditDebitSummary, error)
}

type advertisingSplitDebitView struct {
	ID               string    `json:"id"`
	ChangeID         string    `json:"change_id"`
	OriginalChangeID string    `json:"original_change_id"`
	OriginalCreditID string    `json:"original_credit_id"`
	Kind             string    `json:"kind"`
	Provider         string    `json:"provider"`
	Currency         string    `json:"currency"`
	AmountMinor      string    `json:"amount_minor"`
	FinalizedAt      time.Time `json:"finalized_at"`
	SettledAt        time.Time `json:"settled_at"`
	RecordedAt       time.Time `json:"recorded_at"`
}

func (h *Handler) advertisingSplitDebits(reader advertisingSplitDebitReader, binding adminops.AdvertisingCashScopeLookup, authority advertisingCashReadAuthorizer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		session, capabilities, ok := h.authorize(w, r, adminops.CapabilityPolicy)
		if !ok {
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		query, err := url.ParseQuery(r.URL.RawQuery)
		original, before := query.Get("original_change_id"), query.Get("before_change_id")
		if err != nil || len(query["original_change_id"]) != 1 || !adreconciliation.ValidChangeID(original) || len(query) > 2 || (len(query) == 2 && (len(query["before_change_id"]) != 1 || !adreconciliation.ValidChangeID(before))) {
			writeAdvertisingCashReadError(w, r, adreconciliation.ErrInvalid)
			return
		}
		p := operationPrincipal(session.Principal, capabilities)
		items, err := reader.ListSplitCreditAdjustments(r.Context(), adreconciliation.SplitDebitHistoryRequest{TenantID: p.TenantID, CountryCode: p.Country, OriginalChangeID: original, BeforeChangeID: before, Limit: advertisingCashPageSize + 1}, func(ctx context.Context, tx pgx.Tx) error { return authority.AuthorizeAdCashRead(ctx, tx, p) })
		if err != nil {
			writeAdvertisingCashReadError(w, r, err)
			return
		}
		page := struct {
			Configured bool                        `json:"configured"`
			Items      []advertisingSplitDebitView `json:"items"`
			Next       string                      `json:"next_before_change_id,omitempty"`
		}{Items: []advertisingSplitDebitView{}}
		if binding != nil {
			b, found := binding(p.TenantID, p.Country)
			page.Configured = found && b.SplitDebitsEnabled
		}
		if len(items) > advertisingCashPageSize {
			items = items[:advertisingCashPageSize]
			page.Next = items[len(items)-1].ChangeID
		}
		for _, v := range items {
			page.Items = append(page.Items, advertisingSplitDebitView{v.ChangeID, v.ChangeID, v.OriginalChangeID, v.OriginalCreditID, "SPLIT_CREDIT_DEBIT", v.Provider, v.Currency, strconv.FormatInt(v.AmountMinor, 10), v.PublisherFinalizedAt, v.BankSettledAt, v.RecordedAt})
		}
		writeJSON(w, 200, page)
	}
}
