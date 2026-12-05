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

type advertisingZeroCashReader interface {
	ListZeroCash(context.Context, string, string, string, int, adreconciliation.Guard) ([]adreconciliation.ZeroCashBalance, error)
}
type advertisingZeroCashView struct {
	ID                   string    `json:"id"`
	ChangeID             string    `json:"change_id"`
	Kind                 string    `json:"kind"`
	Provider             string    `json:"provider"`
	Currency             string    `json:"currency"`
	CashAmountMinor      string    `json:"cash_amount_minor"`
	GrossAmountMinor     string    `json:"gross_amount_minor"`
	RemainingAmountMinor string    `json:"remaining_amount_minor"`
	FinalizedAt          time.Time `json:"finalized_at"`
	ConfirmedAt          time.Time `json:"confirmed_at"`
	RecordedAt           time.Time `json:"recorded_at"`
}

func (h *Handler) advertisingZeroCash(reader advertisingZeroCashReader, binding adminops.AdvertisingCashScopeLookup, authority advertisingCashReadAuthorizer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		session, capabilities, ok := h.authorize(w, r, adminops.CapabilityPolicy)
		if !ok {
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		query, err := url.ParseQuery(r.URL.RawQuery)
		before := query.Get("before_change_id")
		if err != nil || len(query) > 1 || len(query) == 1 && (len(query["before_change_id"]) != 1 || !adreconciliation.ValidChangeID(before)) {
			writeAdvertisingCashReadError(w, r, adreconciliation.ErrInvalid)
			return
		}
		principal := operationPrincipal(session.Principal, capabilities)
		items, err := reader.ListZeroCash(r.Context(), principal.TenantID, principal.Country, before, advertisingCashPageSize+1, func(ctx context.Context, tx pgx.Tx) error { return authority.AuthorizeAdCashRead(ctx, tx, principal) })
		if err != nil {
			writeAdvertisingCashReadError(w, r, err)
			return
		}
		page := struct {
			Configured bool                      `json:"configured"`
			Items      []advertisingZeroCashView `json:"items"`
			Next       string                    `json:"next_before_change_id,omitempty"`
		}{Items: []advertisingZeroCashView{}}
		if binding != nil {
			b, found := binding(principal.TenantID, principal.Country)
			page.Configured = found && b.ZeroCashEnabled
		}
		if len(items) > advertisingCashPageSize {
			items = items[:advertisingCashPageSize]
			page.Next = items[len(items)-1].ChangeID
		}
		for _, item := range items {
			page.Items = append(page.Items, advertisingZeroCashView{ID: item.ChangeID, ChangeID: item.ChangeID, Kind: "ZERO_CASH_SETTLEMENT", Provider: item.Provider, Currency: item.Currency, CashAmountMinor: "0", GrossAmountMinor: strconv.FormatInt(item.GrossAmountMinor, 10), RemainingAmountMinor: strconv.FormatInt(item.RemainingMinor, 10), FinalizedAt: item.PublisherFinalizedAt, ConfirmedAt: item.AccountFinalizedAt, RecordedAt: item.RecordedAt})
		}
		writeJSON(w, 200, page)
	}
}
