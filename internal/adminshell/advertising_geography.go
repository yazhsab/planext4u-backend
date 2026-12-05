package adminshell

import (
	"context"
	"errors"
	"net/http"
	"net/url"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/adgeography"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/adreconciliation"
)

type AdvertisingGeographyReader interface {
	List(context.Context, string, string, string, string, int, adgeography.Guard) (adgeography.Status, []adgeography.Summary, error)
	Lines(context.Context, string, string, string, string, string, int, adgeography.Guard) ([]adgeography.SourceLine, error)
}

type advertisingGeographicPage struct {
	Status             adgeography.Status    `json:"status"`
	Items              []adgeography.Summary `json:"items"`
	NextBeforeChangeID string                `json:"next_before_change_id,omitempty"`
	Configured         bool                  `json:"configured"`
}
type advertisingGeographicSourcePage struct {
	Items               []adgeography.SourceLine `json:"items"`
	NextAfterPostalCode string                   `json:"next_after_postal_code,omitempty"`
}

func (h *Handler) advertisingGeographicHistory(reader AdvertisingGeographyReader, binding adminops.AdvertisingCashScopeLookup, authority advertisingCashReadAuthorizer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		session, capabilities, ok := h.authorize(w, r, adminops.CapabilityPolicy)
		if !ok {
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		q, err := url.ParseQuery(r.URL.RawQuery)
		original, before := q.Get("original_change_id"), q.Get("before_change_id")
		if err != nil || len(q["original_change_id"]) != 1 || !adreconciliation.ValidChangeID(original) || len(q) > 2 || len(q) == 2 && (len(q["before_change_id"]) != 1 || !adreconciliation.ValidChangeID(before)) {
			writeAdvertisingGeographicReadError(w, r, adgeography.ErrInvalid)
			return
		}
		p := operationPrincipal(session.Principal, capabilities)
		status, items, err := reader.List(r.Context(), p.TenantID, p.Country, original, before, advertisingCashPageSize+1, func(ctx context.Context, tx pgx.Tx) error { return authority.AuthorizeAdCashRead(ctx, tx, p) })
		if err != nil {
			writeAdvertisingGeographicReadError(w, r, err)
			return
		}
		page := advertisingGeographicPage{Status: status, Items: items}
		if binding != nil {
			b, ok := binding(p.TenantID, p.Country)
			page.Configured = ok && b.GeographicAuthorityID != ""
		}
		if len(items) > advertisingCashPageSize {
			page.Items = items[:advertisingCashPageSize]
			page.NextBeforeChangeID = page.Items[advertisingCashPageSize-1].ChangeID
		}
		writeJSON(w, 200, page)
	}
}

func (h *Handler) advertisingGeographicSources(reader AdvertisingGeographyReader, authority advertisingCashReadAuthorizer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		session, capabilities, ok := h.authorize(w, r, adminops.CapabilityPolicy)
		if !ok {
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		q, err := url.ParseQuery(r.URL.RawQuery)
		original, change, after := q.Get("original_change_id"), q.Get("change_id"), q.Get("after_postal_code")
		if err != nil || len(q["original_change_id"]) != 1 || len(q["change_id"]) != 1 || !adreconciliation.ValidChangeID(original) || !adreconciliation.ValidChangeID(change) || len(q) > 3 || len(q) == 3 && (len(q["after_postal_code"]) != 1 || after == "") {
			writeAdvertisingGeographicReadError(w, r, adgeography.ErrInvalid)
			return
		}
		p := operationPrincipal(session.Principal, capabilities)
		items, err := reader.Lines(r.Context(), p.TenantID, p.Country, original, change, after, advertisingCashPageSize+1, func(ctx context.Context, tx pgx.Tx) error { return authority.AuthorizeAdCashRead(ctx, tx, p) })
		if err != nil {
			writeAdvertisingGeographicReadError(w, r, err)
			return
		}
		page := advertisingGeographicSourcePage{Items: items}
		if len(items) > advertisingCashPageSize {
			page.Items = items[:advertisingCashPageSize]
			page.NextAfterPostalCode = page.Items[advertisingCashPageSize-1].PostalCode
		}
		writeJSON(w, 200, page)
	}
}

func writeAdvertisingGeographicReadError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, adgeography.ErrInvalid) {
		writeAdvertisingCashReadError(w, r, adreconciliation.ErrInvalid)
		return
	}
	if errors.Is(err, adgeography.ErrForbidden) {
		writeAdvertisingCashReadError(w, r, adreconciliation.ErrForbidden)
		return
	}
	writeAdvertisingCashReadError(w, r, err)
}
