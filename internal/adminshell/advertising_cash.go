package adminshell

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/adreconciliation"
)

type AdvertisingCashReader interface {
	List(context.Context, string, string, string, int, adreconciliation.Guard) ([]adreconciliation.Receipt, error)
	ListAdjustments(context.Context, string, string, string, string, int, adreconciliation.Guard) ([]adreconciliation.Receipt, error)
}

type advertisingNettingReader interface {
	ListNetting(context.Context, adreconciliation.NettingHistoryRequest, adreconciliation.Guard) ([]adreconciliation.NettingHistoryLine, error)
}

type advertisingCashReadAuthorizer interface {
	AuthorizeAdCashRead(context.Context, pgx.Tx, adminops.Principal) error
}

const advertisingCashPageSize = 50

type advertisingCashReceiptView struct {
	ID                  string    `json:"id"`
	ChangeID            string    `json:"change_id"`
	Provider            string    `json:"provider"`
	Currency            string    `json:"currency"`
	AmountMinor         string    `json:"amount_minor"`
	FinalizedAt         time.Time `json:"finalized_at"`
	SettledAt           time.Time `json:"settled_at"`
	RecordedAt          time.Time `json:"recorded_at"`
	AdjustedAmountMinor string    `json:"adjusted_amount_minor,omitempty"`
	NetAmountMinor      string    `json:"net_amount_minor,omitempty"`
	NettedInAmountMinor string    `json:"netted_in_amount_minor,omitempty"`
	GrossAmountMinor    string    `json:"gross_amount_minor,omitempty"`
}

type advertisingCashPage struct {
	Items              []advertisingCashReceiptView `json:"items"`
	NextBeforeChangeID string                       `json:"next_before_change_id,omitempty"`
}

type advertisingCashReceiptPage struct {
	advertisingCashPage
	Configured            bool `json:"configured"`
	AdjustmentsConfigured bool `json:"adjustments_configured"`
	NettingConfigured     bool `json:"netting_configured"`
	NettingHistory        bool `json:"netting_history_available"`
}

func (h *Handler) advertisingCashReceipts(reader AdvertisingCashReader, binding adminops.AdvertisingCashScopeLookup, authority advertisingCashReadAuthorizer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		session, capabilities, ok := h.authorize(w, r, adminops.CapabilityPolicy)
		if !ok {
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		query, err := url.ParseQuery(r.URL.RawQuery)
		cursor := query.Get("before_change_id")
		if err != nil || len(query) > 1 || len(query) == 1 && (len(query["before_change_id"]) != 1 || !adreconciliation.ValidChangeID(cursor)) {
			writeProblem(w, r, 422, "ADVERTISING_CASH_REQUEST_INVALID", "Use the selected country and a receipt cursor from the previous page.")
			return
		}
		p := operationPrincipal(session.Principal, capabilities)
		items, err := reader.List(r.Context(), p.TenantID, p.Country, cursor, advertisingCashPageSize+1, func(ctx context.Context, tx pgx.Tx) error {
			return authority.AuthorizeAdCashRead(ctx, tx, p)
		})
		if err != nil {
			writeAdvertisingCashReadError(w, r, err)
			return
		}
		var account adminops.AdvertisingCashBinding
		var configured bool
		if binding != nil {
			account, configured = binding(p.TenantID, p.Country)
		}
		_, history := reader.(advertisingNettingReader)
		writeJSON(w, 200, advertisingCashReceiptPage{
			advertisingCashPage: newAdvertisingCashPage(items, true), Configured: configured,
			AdjustmentsConfigured: configured && account.AdjustmentsEnabled,
			NettingConfigured:     configured && account.NettingEnabled, NettingHistory: history,
		})
	}
}

func (h *Handler) advertisingCashAdjustments(reader AdvertisingCashReader, authority advertisingCashReadAuthorizer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		session, capabilities, ok := h.authorize(w, r, adminops.CapabilityPolicy)
		if !ok {
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		query, err := url.ParseQuery(r.URL.RawQuery)
		original, cursor := query.Get("original_change_id"), query.Get("before_change_id")
		if err != nil || len(query["original_change_id"]) != 1 || !adreconciliation.ValidChangeID(original) ||
			len(query) > 2 || (len(query) == 2 && (len(query["before_change_id"]) != 1 || !adreconciliation.ValidChangeID(cursor))) {
			writeAdvertisingCashReadError(w, r, adreconciliation.ErrInvalid)
			return
		}
		p := operationPrincipal(session.Principal, capabilities)
		items, err := reader.ListAdjustments(r.Context(), p.TenantID, p.Country, original, cursor, advertisingCashPageSize+1, func(ctx context.Context, tx pgx.Tx) error {
			return authority.AuthorizeAdCashRead(ctx, tx, p)
		})
		if err != nil {
			writeAdvertisingCashReadError(w, r, err)
			return
		}
		writeJSON(w, 200, newAdvertisingCashPage(items, false))
	}
}

func newAdvertisingCashPage(items []adreconciliation.Receipt, totals bool) advertisingCashPage {
	page := advertisingCashPage{Items: []advertisingCashReceiptView{}}
	if len(items) > advertisingCashPageSize {
		items = items[:advertisingCashPageSize]
		page.NextBeforeChangeID = items[advertisingCashPageSize-1].ChangeID
	}
	for _, receipt := range items {
		item := advertisingCashReceiptView{
			ID: receipt.ChangeID, ChangeID: receipt.ChangeID, Provider: receipt.Provider, Currency: receipt.Currency,
			AmountMinor: strconv.FormatInt(receipt.AmountMinor, 10), FinalizedAt: receipt.RemittanceFinalizedAt,
			SettledAt: receipt.BankSettledAt, RecordedAt: receipt.RecordedAt,
		}
		if totals {
			item.AdjustedAmountMinor = strconv.FormatInt(receipt.AdjustedAmountMinor, 10)
			item.NettedInAmountMinor = strconv.FormatInt(receipt.NettedInAmountMinor, 10)
			gross := receipt.AmountMinor + receipt.NettedInAmountMinor
			item.GrossAmountMinor = strconv.FormatInt(gross, 10)
			item.NetAmountMinor = strconv.FormatInt(gross-receipt.AdjustedAmountMinor, 10)
		}
		page.Items = append(page.Items, item)
	}
	return page
}

func writeAdvertisingCashReadError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, adminops.ErrForbidden), errors.Is(err, adreconciliation.ErrForbidden):
		writeProblem(w, r, 403, "ADVERTISING_CASH_FORBIDDEN", "The receipt workspace is not available to this administrator.")
	case errors.Is(err, adreconciliation.ErrNotFound):
		writeProblem(w, r, 404, "ADVERTISING_CASH_RECEIPT_NOT_FOUND", "The original receipt is not available in this country context.")
	case errors.Is(err, adreconciliation.ErrInvalid):
		writeProblem(w, r, 422, "ADVERTISING_CASH_REQUEST_INVALID", "Use a receipt from the selected country and a cursor from the previous page.")
	default:
		writeProblem(w, r, 503, "ADVERTISING_CASH_UNAVAILABLE", "Verified cash records could not be read. Try again.")
	}
}
