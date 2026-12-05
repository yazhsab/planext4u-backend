package adminshell

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/adreconciliation"
)

var nettingCursor = regexp.MustCompile(`^[a-f0-9]{64}$`)

type nettingHistoryLineView struct {
	ID               string    `json:"id"`
	NettingChangeID  string    `json:"netting_change_id"`
	OriginalChangeID string    `json:"original_change_id"`
	Currency         string    `json:"currency"`
	AmountMinor      string    `json:"amount_minor"`
	FinalizedAt      time.Time `json:"finalized_at"`
	RecordedAt       time.Time `json:"recorded_at"`
	SettlementKind   string    `json:"settlement_kind,omitempty"`
}

func (h *Handler) advertisingNettingHistory(reader advertisingNettingReader, authority advertisingCashReadAuthorizer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		session, capabilities, ok := h.authorize(w, r, adminops.CapabilityPolicy)
		if !ok {
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		query, err := url.ParseQuery(r.URL.RawQuery)
		receipt, direction, cursor := query.Get("receipt_change_id"), query.Get("direction"), query.Get("before_id")
		if err != nil || len(query) < 2 || len(query) > 3 || len(query["receipt_change_id"]) != 1 || len(query["direction"]) != 1 ||
			!adreconciliation.ValidChangeID(receipt) || (direction != adreconciliation.NettingIncoming && direction != adreconciliation.NettingOutgoing) ||
			(len(query) == 3 && (len(query["before_id"]) != 1 || !nettingCursor.MatchString(cursor))) {
			writeAdvertisingCashReadError(w, r, adreconciliation.ErrInvalid)
			return
		}
		p := operationPrincipal(session.Principal, capabilities)
		lines, err := reader.ListNetting(r.Context(), adreconciliation.NettingHistoryRequest{
			TenantID: p.TenantID, CountryCode: p.Country, ReceiptChangeID: receipt, Direction: direction, BeforeID: cursor, Limit: advertisingCashPageSize + 1,
		}, func(ctx context.Context, tx pgx.Tx) error { return authority.AuthorizeAdCashRead(ctx, tx, p) })
		if err != nil {
			writeAdvertisingCashReadError(w, r, err)
			return
		}
		page := struct {
			Items  []nettingHistoryLineView `json:"items"`
			NextID string                   `json:"next_before_id,omitempty"`
		}{Items: []nettingHistoryLineView{}}
		if len(lines) > advertisingCashPageSize {
			lines = lines[:advertisingCashPageSize]
			page.NextID = lines[len(lines)-1].ID
		}
		for _, line := range lines {
			page.Items = append(page.Items, nettingHistoryLineView{line.ID, line.NettingChangeID, line.OriginalChangeID, line.Currency,
				strconv.FormatInt(line.AmountMinor, 10), line.FinalizedAt, line.RecordedAt, line.SettlementKind})
		}
		writeJSON(w, 200, page)
	}
}
