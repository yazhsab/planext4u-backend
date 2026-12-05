package carrier

import (
	"context"
	"crypto/sha256"
	"encoding/hex"

	"github.com/jackc/pgx/v5"
)

// PostgresCustodyVerifier composes the separate Ordering and Payment owners.
// The caller uses Fulfillment runtime credentials, with EXECUTE on only the
// two scoped readers. Consignment approval has its own Ordering owner lifecycle.
type PostgresCustodyVerifier struct{}

func (PostgresCustodyVerifier) VerifyPrepaidStandard(ctx context.Context, tx pgx.Tx, request CustodyRequest) (VerifiedCustody, error) {
	scope := request.Scope
	var proof VerifiedCustody
	var reference, approvalDigest, captureDigest string
	const orderingProof = `SELECT payment_id::text,method,currency,total_minor,checkout_reference,approval_sha256
		FROM ordering.verify_carrier_product_custody($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`
	if err := tx.QueryRow(ctx, orderingProof, scope.TenantID, scope.Country, scope.CustomerID, scope.VendorID, scope.OrderID,
		shipmentArg(scope.ShipmentID), request.ExpectedRevision, request.AuthorityID, request.GenerationID, request.ConsignmentReference).
		Scan(&proof.PaymentID, &proof.PaymentMethod, &proof.Currency, &proof.OrderTotalMinor, &reference, &approvalDigest); err != nil {
		return VerifiedCustody{}, databaseError(err)
	}
	const paymentProof = `SELECT state,capture_sha256 FROM payment.verify_carrier_prepaid_product_capture($1,$2,$3,$4,$5,$6,$7,$8)`
	if err := tx.QueryRow(ctx, paymentProof, scope.TenantID, scope.Country, scope.CustomerID, proof.PaymentID, reference,
		proof.PaymentMethod, proof.OrderTotalMinor, proof.Currency).Scan(&proof.PaymentState, &captureDigest); err != nil {
		return VerifiedCustody{}, databaseError(err)
	}
	if !digestPattern.MatchString(approvalDigest) || !digestPattern.MatchString(captureDigest) {
		return VerifiedCustody{}, ErrUnavailable
	}
	binding := sha256.Sum256([]byte("p4u-carrier-product-authorization-v1\x00" + approvalDigest + "\x00" + captureDigest))
	proof.Request = request
	proof.FulfillmentMode = "STANDARD"
	proof.OrderingState = "READY_FOR_HANDOVER"
	proof.CapturedMinor = proof.OrderTotalMinor
	proof.AuthorizationHash = hex.EncodeToString(binding[:])
	return proof, nil
}
