package booking

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/payment"
)

type HoldPriceQuote struct {
	Fingerprint      string      `json:"fingerprint"`
	OfferingRevision int64       `json:"offering_revision"`
	Price            Money       `json:"price"`
	Advance          Money       `json:"advance"`
	PaymentMode      PaymentMode `json:"payment_mode"`
}
type holdPriceTerms struct {
	OfferingID string      `json:"offering_id"`
	ProviderID string      `json:"provider_id"`
	Revision   int64       `json:"revision"`
	Price      Money       `json:"price"`
	Advance    Money       `json:"advance"`
	Mode       PaymentMode `json:"payment_mode"`
}

func loadHoldPriceTerms(ctx context.Context, tx pgx.Tx, scope Scope, slotID string) (holdPriceTerms, error) {
	var v holdPriceTerms
	err := tx.QueryRow(ctx, `SELECT o.id::text,o.provider_id::text,o.revision,o.price_minor,o.advance_minor,o.currency,o.payment_mode FROM booking.offerings o JOIN booking.slots s ON s.offering_id=o.id WHERE s.id=$1 AND o.tenant_id=$2 AND o.country=$3 AND o.active`, slotID, scope.TenantID, scope.Country).Scan(&v.OfferingID, &v.ProviderID, &v.Revision, &v.Price.AmountMinor, &v.Advance.AmountMinor, &v.Price.Currency, &v.Mode)
	v.Advance.Currency = v.Price.Currency
	return v, err
}
func holdPriceFingerprint(scope Scope, holdID, slotID string, v holdPriceTerms) string {
	raw, _ := json.Marshal(struct {
		Scope          Scope
		HoldID, SlotID string
		Terms          holdPriceTerms
	}{scope, holdID, slotID, v})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
func saveHoldPrice(ctx context.Context, tx pgx.Tx, scope Scope, value *SlotHold) error {
	terms, err := loadHoldPriceTerms(ctx, tx, scope, value.SlotID)
	if err != nil {
		return err
	}
	fp := holdPriceFingerprint(scope, value.ID, value.SlotID, terms)
	raw, _ := json.Marshal(terms)
	_, err = tx.Exec(ctx, `INSERT INTO booking.hold_price_quotes(hold_id,tenant_id,country,customer_identity_id,offering_id,offering_revision,fingerprint,snapshot,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, value.ID, scope.TenantID, scope.Country, scope.CustomerID, terms.OfferingID, terms.Revision, fp, raw, value.CreatedAt)
	if err != nil {
		return err
	}
	value.PriceQuote = &HoldPriceQuote{Fingerprint: fp, OfferingRevision: terms.Revision, Price: terms.Price, Advance: terms.Advance, PaymentMode: terms.Mode}
	return nil
}
func (s *PostgresService) validateReviewedHoldPrice(ctx context.Context, tx pgx.Tx, scope Scope, slotID string, offering Offering, request CreateBookingRequest) error {
	required := request.HoldQuoteFingerprint != "" || (request.PaymentMethod == payment.MethodWallet && s.supplierTerms != nil)
	if !required {
		return nil
	}
	var raw []byte
	var fp string
	err := tx.QueryRow(ctx, `SELECT snapshot,fingerprint FROM booking.hold_price_quotes WHERE hold_id=$1 AND tenant_id=$2 AND country=$3 AND customer_identity_id=$4`, request.HoldID, scope.TenantID, scope.Country, scope.CustomerID).Scan(&raw, &fp)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrPriceChanged
	}
	if err != nil {
		return err
	}
	var saved holdPriceTerms
	if json.Unmarshal(raw, &saved) != nil || request.HoldQuoteFingerprint != fp || fp != holdPriceFingerprint(scope, request.HoldID, slotID, saved) {
		return ErrPriceChanged
	}
	live, err := loadHoldPriceTerms(ctx, tx, scope, slotID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrPriceChanged
	}
	if err != nil {
		return err
	}
	if live != saved || offering.ID != saved.OfferingID || offering.ProviderID != saved.ProviderID || offering.Price != saved.Price || offering.Advance != saved.Advance || offering.PaymentMode != saved.Mode {
		return ErrPriceChanged
	}
	return nil
}
