package adminshell

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/supply"
)

type VendorBankReplacementReader interface {
	Review(ctx context.Context, tenantID, country, proposalID string) (supply.VendorBankReplacementReview, error)
	ListPending(context.Context, string, string, string, int, func(context.Context, pgx.Tx) error) (supply.VendorBankReplacementReviewPage, error)
}

type vendorBankReplacementReviewResponse struct {
	ID                          string    `json:"id"`
	ExpectedApplicationRevision int64     `json:"expected_application_revision"`
	Status                      string    `json:"status"`
	CandidateLast4              string    `json:"candidate_last4"`
	CreatedAt                   time.Time `json:"created_at"`
	UpdatedAt                   time.Time `json:"updated_at"`
	AppliedApplicationRevision  int64     `json:"applied_application_revision,omitempty"`
	VendorID                    string    `json:"vendor_id"`
	CurrentLast4                string    `json:"current_last4,omitempty"`
	CurrentApplicationRevision  int64     `json:"current_application_revision"`
}

func vendorBankReplacementReviewView(review supply.VendorBankReplacementReview) vendorBankReplacementReviewResponse {
	return vendorBankReplacementReviewResponse{
		ID: review.ID, ExpectedApplicationRevision: review.ExpectedApplicationRevision,
		Status: review.Status, CandidateLast4: review.CandidateLast4,
		CreatedAt: review.CreatedAt, UpdatedAt: review.UpdatedAt,
		AppliedApplicationRevision: review.AppliedApplicationRevision, VendorID: review.VendorID,
		CurrentLast4: review.CurrentLast4, CurrentApplicationRevision: review.CurrentApplicationRevision,
	}
}

func (h *Handler) vendorBankReplacementReview(reader VendorBankReplacementReader) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		session, _, ok := h.authorize(w, r, adminops.CapabilityPolicy)
		if !ok {
			return
		}
		p := session.Principal
		if p.SelectedCountry != "IN" {
			writeProblem(w, r, http.StatusNotFound, "VENDOR_BANK_REPLACEMENT_NOT_FOUND", "The proposal is unavailable in this country.")
			return
		}
		proposalID := r.PathValue("proposal_id")
		id, err := uuid.Parse(proposalID)
		if r.URL.RawQuery != "" || err != nil || id == uuid.Nil || id.String() != proposalID {
			writeProblem(w, r, http.StatusUnprocessableEntity, "VENDOR_BANK_REPLACEMENT_INVALID", "Enter the exact vendor proposal ID.")
			return
		}
		review, err := reader.Review(r.Context(), p.TenantID, p.SelectedCountry, proposalID)
		switch {
		case err == nil:
			writeJSON(w, http.StatusOK, vendorBankReplacementReviewView(review))
		case errors.Is(err, supply.ErrNotFound), errors.Is(err, supply.ErrForbidden):
			writeProblem(w, r, http.StatusNotFound, "VENDOR_BANK_REPLACEMENT_NOT_FOUND", "The proposal is unavailable in this country.")
		default:
			writeProblem(w, r, http.StatusServiceUnavailable, "VENDOR_BANK_REPLACEMENT_UNAVAILABLE", "The proposal could not be checked. Try again.")
		}
	}
}
