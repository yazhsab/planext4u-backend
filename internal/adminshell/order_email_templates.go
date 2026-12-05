package adminshell

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/adminops"
)

const OrderEmailTemplatesPath = "/admin/api/v1/support/order-email-templates"
const orderEmailTemplatesPage = "/support/email-templates"
const orderEmailHistoryPageSize = 20

type orderEmailTemplateVersion struct {
	Version     int64     `json:"version"`
	Subject     string    `json:"subject"`
	Body        string    `json:"body"`
	ChangeID    string    `json:"change_id"`
	PublishedAt time.Time `json:"published_at"`
}

type orderEmailTemplateHistory struct {
	ActiveVersion int64                       `json:"active_version"`
	Items         []orderEmailTemplateVersion `json:"items"`
	NextBefore    int64                       `json:"next_before,omitempty"`
}

func parseOrderEmailVersionCursor(raw string) (*int64, bool) {
	if raw == "" {
		return nil, true
	}
	if len(raw) > 64 {
		return nil, false
	}
	query, err := url.ParseQuery(raw)
	if err != nil || len(query) != 1 || len(query["before"]) != 1 {
		return nil, false
	}
	value := query["before"][0]
	version, err := strconv.ParseInt(value, 10, 64)
	if err != nil || strconv.FormatInt(version, 10) != value || version < 1 || version > 1_000_000 {
		return nil, false
	}
	return &version, true
}

func (h *Handler) orderEmailTemplates(w http.ResponseWriter, r *http.Request) {
	session, capabilities, allowed := h.authorize(w, r, CapabilitySupportManage)
	if !allowed {
		return
	}
	principal := operationPrincipal(session.Principal, capabilities)
	if principal.Country != "IN" {
		writeProblem(w, r, http.StatusNotFound, "ORDER_EMAIL_TEMPLATES_NOT_FOUND", "Order email templates are unavailable in this country.")
		return
	}
	access, _ := policyAccess(r.Context())
	if access.Managed {
		principal.Roles = nil
	}
	before, ok := parseOrderEmailVersionCursor(r.URL.RawQuery)
	if !ok {
		writeProblem(w, r, http.StatusUnprocessableEntity, "ORDER_EMAIL_TEMPLATE_FILTER_INVALID", "Use a version from the order email history.")
		return
	}
	page, err := h.emailDeliveries.orderEmailTemplateHistory(r, principal, before)
	switch {
	case errors.Is(err, adminops.ErrForbidden):
		writeProblem(w, r, http.StatusForbidden, "ORDER_EMAIL_TEMPLATES_FORBIDDEN", "Order email templates are unavailable to this administrator.")
	case err != nil:
		writeProblem(w, r, http.StatusServiceUnavailable, "ORDER_EMAIL_TEMPLATES_UNAVAILABLE", "Order email templates could not be loaded. Try again.")
	default:
		writeJSON(w, http.StatusOK, page)
	}
}

func (review *PostgresEmailDeliveryReview) orderEmailTemplateHistory(r *http.Request, principal adminops.Principal, before *int64) (orderEmailTemplateHistory, error) {
	ctx := r.Context()
	page := orderEmailTemplateHistory{Items: make([]orderEmailTemplateVersion, 0, orderEmailHistoryPageSize)}
	tx, err := review.begin(ctx, principal)
	if err != nil {
		return page, err
	}
	defer tx.Rollback(ctx)
	err = tx.QueryRow(ctx, `
        SELECT COALESCE((SELECT p.version FROM notification.admin_order_confirmation_versions($1::text::uuid,$2,NULL,1) p),0),
            COALESCE((SELECT jsonb_agg(to_jsonb(p) ORDER BY p.version DESC)
                FROM notification.admin_order_confirmation_versions($1::text::uuid,$2,$3,$4) p),'[]'::jsonb)
        `, principal.TenantID, principal.Country, before, orderEmailHistoryPageSize+1).Scan(&page.ActiveVersion, &page.Items)
	if err != nil {
		return page, err
	}
	for i := range page.Items {
		page.Items[i].PublishedAt = page.Items[i].PublishedAt.UTC()
	}
	if len(page.Items) > orderEmailHistoryPageSize {
		page.Items = page.Items[:orderEmailHistoryPageSize]
		page.NextBefore = page.Items[orderEmailHistoryPageSize-1].Version
	}
	return page, tx.Commit(ctx)
}
