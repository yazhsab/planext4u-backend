package payment

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/financial"
)

func (service *PostgresService) hostedCaptureEvidenceReady(ctx context.Context) error {
	const recorder = "payment.record_hosted_capture_evidence(uuid,text,uuid,uuid,text,text,text,bigint,text,text,text,text,timestamptz)"
	const bookingProof = "payment.saved_address_booking_hosted_capture_closed(uuid,text,uuid,uuid,uuid,text,text,bigint,text,timestamptz)"
	var ready bool
	err := service.pool.QueryRow(ctx, `
		SELECT COALESCE(
			has_function_privilege(to_regprocedure($1),'EXECUTE')
			AND has_function_privilege('planext4u_payment_runtime',to_regprocedure($1),'EXECUTE')
			AND has_function_privilege('planext4u_booking_owner',to_regprocedure($2),'EXECUTE')
			AND NOT has_function_privilege('planext4u_booking_runtime',to_regprocedure($2),'EXECUTE')
			AND NOT has_table_privilege('planext4u_payment_runtime',to_regclass('payment.hosted_capture_evidence'),
				'SELECT,INSERT,UPDATE,DELETE,TRUNCATE'),false)`, recorder, bookingProof).Scan(&ready)
	if err != nil {
		return fmt.Errorf("check hosted capture evidence readiness: %w", err)
	}
	if !ready {
		return errors.New("hosted capture evidence authority is unavailable")
	}
	return nil
}

// Both sources have already authenticated the raw provider response. A
// normalized legacy event or a generic verifier has no evidence digest here.
// Insertion is idempotent and the caller enqueues a newer outcome before commit.
func recordHostedCaptureEvidence(ctx context.Context, tx pgx.Tx, value Payment, source string, eventID *string, digest string, now time.Time) (bool, error) {
	validTender := (value.scope.Country == "IN" && value.Method == MethodRazorpay && value.Amount.Currency == "INR") ||
		(value.scope.Country == "NG" && value.Method == MethodPaystack && value.Amount.Currency == "NGN" &&
			strings.HasPrefix(value.ProviderTransactionReference, "paystack-") &&
			validPaystackTransactionID(strings.TrimPrefix(value.ProviderTransactionReference, "paystack-")))
	if digest == "" || !validTender || value.Amount.AmountMinor < 1 || value.Amount.AmountMinor > financial.MaxSafeMinor ||
		!safeID(value.ProviderReference) || !safeID(value.ProviderTransactionReference) ||
		value.RefundAmount != nil || value.ProviderRefundReference != "" {
		return false, nil
	}
	var inserted bool
	err := tx.QueryRow(ctx, `SELECT payment.record_hosted_capture_evidence($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`,
		value.scope.TenantID, value.scope.Country, value.scope.CustomerID, value.ID, value.Method, value.ProviderReference,
		value.ProviderTransactionReference, value.Amount.AmountMinor, value.Amount.Currency, source, eventID, digest, now).Scan(&inserted)
	if err != nil {
		return false, fmt.Errorf("record hosted capture evidence: %w", err)
	}
	return inserted, nil
}
