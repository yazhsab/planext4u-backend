package adminshell

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/supply"
)

type vendorBankReplacementQueueAuthorizer interface {
	AuthorizeVendorBankReplacementQueue(context.Context, pgx.Tx, adminops.Principal) error
}

type vendorBankReplacementReviewPageResponse struct {
	Items      []vendorBankReplacementReviewResponse `json:"items"`
	NextCursor string                                `json:"next_cursor,omitempty"`
}

func (h *Handler) vendorBankReplacementQueue(reader VendorBankReplacementReader, authority vendorBankReplacementQueueAuthorizer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		session, capabilities, ok := h.authorize(w, r, adminops.CapabilityPolicy)
		if !ok {
			return
		}
		principal := operationPrincipal(session.Principal, capabilities)
		if principal.Country != "IN" {
			writeProblem(w, r, http.StatusNotFound, "VENDOR_BANK_REPLACEMENT_NOT_FOUND", "The proposal queue is unavailable in this country.")
			return
		}
		cursor, limit, ok := parseVendorBankReplacementQueueQuery(r.URL.RawQuery)
		if !ok {
			writeVendorBankReplacementQueueInvalid(w, r)
			return
		}
		page, err := reader.ListPending(r.Context(), principal.TenantID, principal.Country, cursor, limit, func(ctx context.Context, tx pgx.Tx) error {
			return authority.AuthorizeVendorBankReplacementQueue(ctx, tx, principal)
		})
		switch {
		case errors.Is(err, adminops.ErrForbidden), errors.Is(err, supply.ErrForbidden):
			writeProblem(w, r, http.StatusForbidden, "VENDOR_BANK_REPLACEMENT_FORBIDDEN", "The proposal queue is unavailable to this administrator.")
		case errors.Is(err, supply.ErrInvalidRequest):
			writeVendorBankReplacementQueueInvalid(w, r)
		case err != nil:
			writeProblem(w, r, http.StatusServiceUnavailable, "VENDOR_BANK_REPLACEMENT_UNAVAILABLE", "The proposal queue could not be read. Try again.")
		default:
			response := vendorBankReplacementReviewPageResponse{Items: make([]vendorBankReplacementReviewResponse, 0, len(page.Items)), NextCursor: page.NextCursor}
			for _, item := range page.Items {
				response.Items = append(response.Items, vendorBankReplacementReviewView(item))
			}
			writeJSON(w, http.StatusOK, response)
		}
	}
}

func parseVendorBankReplacementQueueQuery(raw string) (cursor string, limit int, valid bool) {
	if len(raw) > 256 {
		return "", 0, false
	}
	query, err := url.ParseQuery(raw)
	if err != nil {
		return "", 0, false
	}
	limit = supply.VendorBankReplacementQueueDefault
	for key, values := range query {
		if len(values) != 1 {
			return "", 0, false
		}
		switch key {
		case "cursor":
			cursor = values[0]
			id, err := uuid.Parse(cursor)
			if err != nil || id == uuid.Nil || id.String() != cursor {
				return "", 0, false
			}
		case "limit":
			value, err := strconv.Atoi(values[0])
			if err != nil || strconv.Itoa(value) != values[0] || value < 1 || value > supply.VendorBankReplacementQueueMax {
				return "", 0, false
			}
			limit = value
		default:
			return "", 0, false
		}
	}
	return cursor, limit, true
}

func writeVendorBankReplacementQueueInvalid(w http.ResponseWriter, r *http.Request) {
	writeProblem(w, r, http.StatusUnprocessableEntity, "VENDOR_BANK_REPLACEMENT_QUEUE_INVALID", "Use a page size from 1 to 50 and a cursor from this proposal queue.")
}
