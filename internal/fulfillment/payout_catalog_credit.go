package fulfillment

import (
	"context"
	"encoding/json"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"github.com/yazhsab/planext4u-backend/internal/settlementsource"
	"time"
)

func (s *PostgresService) seedAuthoritativeOrderSettlement(actor Actor, account, reference, kind, vendor string, checkout order.CheckoutSnapshot, gross Money, commission, tax int64, cooling time.Duration) (LedgerEntry, error) {
	if account != vendor || kind != "VENDOR_ORDER_SETTLEMENT" {
		return LedgerEntry{}, ErrInvalidRequest
	}
	snapshot, _ := json.Marshal(map[string]any{"source_kind": settlementsource.SourceCatalog, "reference_id": reference, "account_id": account, "application_role": "VENDOR", "vendor_id": vendor, "order_checkout": checkout})
	fingerprint, err := canonicalSourceFingerprint(snapshot)
	if err != nil {
		return LedgerEntry{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), fulfillmentOperationTimeout)
	defer cancel()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return LedgerEntry{}, err
	}
	defer tx.Rollback(ctx)
	if err = payoutLock(ctx, tx, actor.TenantID, actor.Country, account); err != nil {
		return LedgerEntry{}, err
	}
	now := s.Now()
	version := "order:" + checkout.PricingPolicyVersion + ":" + checkout.CommercialPolicyVersion
	value := LedgerEntry{ID: fulfillmentUUID("ledger", account+":"+reference+":"+kind), AccountID: account, ReferenceID: reference, Kind: kind, Gross: gross, Commission: Money{AmountMinor: commission, Currency: gross.Currency}, Tax: Money{AmountMinor: tax, Currency: gross.Currency}, Net: Money{AmountMinor: gross.AmountMinor - commission - tax, Currency: gross.Currency}, CalculationVersion: version, AvailableAt: now.Add(cooling), CreatedAt: now, tenantID: actor.TenantID, country: actor.Country}
	_, err = tx.Exec(ctx, `INSERT INTO fulfillment.ledger_entries(id,tenant_id,country,account_identity_id,reference_id,kind,gross_minor,commission_minor,tax_minor,net_minor,currency,calculation_version,available_at,created_at,source_kind,source_snapshot,source_fingerprint) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,'CATALOG',$15,$16) ON CONFLICT(account_identity_id,reference_id,kind) DO NOTHING`, value.ID, actor.TenantID, actor.Country, account, reference, kind, gross.AmountMinor, commission, tax, value.Net.AmountMinor, gross.Currency, version, value.AvailableAt, now, snapshot, fingerprint)
	if err != nil {
		return LedgerEntry{}, mapFulfillmentError(err)
	}
	stored, err := loadPostgresLedgerEntry(ctx, tx, actor.TenantID, actor.Country, account, reference, kind)
	if err != nil {
		return LedgerEntry{}, err
	}
	// A conflicting earlier/manual credit cannot acquire source authority just
	// because a later worker presented a valid purchase with the same reference.
	var savedFingerprint string
	if err = tx.QueryRow(ctx, `SELECT source_fingerprint FROM fulfillment.ledger_entries WHERE id=$1`, stored.ID).Scan(&savedFingerprint); err != nil {
		return LedgerEntry{}, err
	}
	if savedFingerprint != fingerprint {
		return LedgerEntry{}, ErrConflict
	}
	_, _, validator := s.payoutConfiguration.current()
	if validator == nil {
		return LedgerEntry{}, ErrPayoutAuthority
	}
	entries, err := payoutEntries(ctx, tx, actor.TenantID, actor.Country, account, []string{stored.ID})
	if err != nil {
		return LedgerEntry{}, err
	}
	if _, err = validator(ctx, tx, settlementsource.Scope{TenantID: actor.TenantID, Country: actor.Country, AccountID: account, ApplicationRole: "VENDOR"}, entries); err != nil {
		return LedgerEntry{}, err
	}
	return stored, tx.Commit(ctx)
}
