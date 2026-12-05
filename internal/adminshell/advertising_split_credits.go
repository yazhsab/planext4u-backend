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

type advertisingSplitCreditReader interface {
	ListSplitCredits(context.Context, string, string, string, int, adreconciliation.Guard) ([]adreconciliation.SplitCreditSummary, error)
	ListSplitBankCredits(context.Context, adreconciliation.SplitCreditHistoryRequest, adreconciliation.Guard) ([]adreconciliation.SplitBankCredit, error)
}

type advertisingSplitCreditView struct {
	ID                   string    `json:"id"`
	ChangeID             string    `json:"change_id"`
	Kind                 string    `json:"kind"`
	Provider             string    `json:"provider"`
	Currency             string    `json:"currency"`
	CashAmountMinor      string    `json:"cash_amount_minor"`
	GrossAmountMinor     string    `json:"gross_amount_minor"`
	RemainingAmountMinor string    `json:"remaining_amount_minor"`
	CreditCount          int       `json:"credit_count"`
	FinalizedAt          time.Time `json:"finalized_at"`
	ConfirmedAt          time.Time `json:"confirmed_at"`
	RecordedAt           time.Time `json:"recorded_at"`
}
type advertisingSplitBankCreditView struct {
	ID                 string    `json:"id"`
	SettlementChangeID string    `json:"settlement_change_id"`
	Currency           string    `json:"currency"`
	AmountMinor        string    `json:"amount_minor"`
	SettledAt          time.Time `json:"settled_at"`
}

func (h *Handler) advertisingSplitCredits(reader advertisingSplitCreditReader, binding adminops.AdvertisingCashScopeLookup, authority advertisingCashReadAuthorizer) http.HandlerFunc {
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
		p := operationPrincipal(session.Principal, capabilities)
		items, err := reader.ListSplitCredits(r.Context(), p.TenantID, p.Country, before, advertisingCashPageSize+1, func(ctx context.Context, tx pgx.Tx) error { return authority.AuthorizeAdCashRead(ctx, tx, p) })
		if err != nil {
			writeAdvertisingCashReadError(w, r, err)
			return
		}
		page := struct {
			Configured bool                         `json:"configured"`
			Items      []advertisingSplitCreditView `json:"items"`
			Next       string                       `json:"next_before_change_id,omitempty"`
		}{Items: []advertisingSplitCreditView{}}
		if binding != nil {
			b, found := binding(p.TenantID, p.Country)
			page.Configured = found && b.SplitCreditsEnabled
		}
		if len(items) > advertisingCashPageSize {
			items = items[:advertisingCashPageSize]
			page.Next = items[len(items)-1].ChangeID
		}
		for _, v := range items {
			page.Items = append(page.Items, advertisingSplitCreditView{v.ChangeID, v.ChangeID, "SPLIT_CREDIT_SETTLEMENT", v.Provider, v.Currency, strconv.FormatInt(v.CashAmountMinor, 10), strconv.FormatInt(v.GrossAmountMinor, 10), strconv.FormatInt(v.RemainingMinor, 10), v.CreditCount, v.PublisherFinalizedAt, v.AccountFinalizedAt, v.RecordedAt})
		}
		writeJSON(w, 200, page)
	}
}

func (h *Handler) advertisingSplitBankCredits(reader advertisingSplitCreditReader, authority advertisingCashReadAuthorizer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		session, capabilities, ok := h.authorize(w, r, adminops.CapabilityPolicy)
		if !ok {
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		query, err := url.ParseQuery(r.URL.RawQuery)
		settlement, before := query.Get("settlement_change_id"), query.Get("before_id")
		if err != nil || len(query) < 1 || len(query) > 2 || len(query["settlement_change_id"]) != 1 || !adreconciliation.ValidChangeID(settlement) || len(query) == 2 && (len(query["before_id"]) != 1 || !nettingCursor.MatchString(before)) {
			writeAdvertisingCashReadError(w, r, adreconciliation.ErrInvalid)
			return
		}
		p := operationPrincipal(session.Principal, capabilities)
		items, err := reader.ListSplitBankCredits(r.Context(), adreconciliation.SplitCreditHistoryRequest{TenantID: p.TenantID, CountryCode: p.Country, SettlementChangeID: settlement, BeforeID: before, Limit: advertisingCashPageSize + 1}, func(ctx context.Context, tx pgx.Tx) error { return authority.AuthorizeAdCashRead(ctx, tx, p) })
		if err != nil {
			writeAdvertisingCashReadError(w, r, err)
			return
		}
		page := struct {
			Items []advertisingSplitBankCreditView `json:"items"`
			Next  string                           `json:"next_before_id,omitempty"`
		}{Items: []advertisingSplitBankCreditView{}}
		if len(items) > advertisingCashPageSize {
			items = items[:advertisingCashPageSize]
			page.Next = items[len(items)-1].ID
		}
		for _, v := range items {
			page.Items = append(page.Items, advertisingSplitBankCreditView{v.ID, v.SettlementChangeID, v.Currency, strconv.FormatInt(v.AmountMinor, 10), v.SettledAt})
		}
		writeJSON(w, 200, page)
	}
}
