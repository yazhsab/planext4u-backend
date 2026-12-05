package supplierterms

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/financial"
)

func requestValid(r Request) bool {
	return id(r.TenantID) && id(r.CustomerID) && id(r.SourceID) && id(r.PayeeID) && countryCurrency(r.Country) != "" && r.Currency == countryCurrency(r.Country) && grossBasis(r.SourceKind) != "" && r.GrossMinor > 0 && r.GrossMinor <= financial.MaxSafeMinor
}
func (s *Service) AuthorizeInTransaction(ctx context.Context, tx pgx.Tx, r Request) (Snapshot, error) {
	if ctx == nil || tx == nil || !requestValid(r) {
		return Snapshot{}, ErrInvalid
	}
	var isolation string
	if err := tx.QueryRow(ctx, `SHOW transaction_isolation`).Scan(&isolation); err != nil {
		return Snapshot{}, err
	}
	if isolation != "read committed" {
		return Snapshot{}, ErrInvalid
	}
	for _, key := range []string{"organization:" + r.TenantID, "commercialgeo:" + r.TenantID} {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended($1,0))`, key); err != nil {
			return Snapshot{}, err
		}
	}
	if err := policyLock(ctx, tx, r.TenantID, r.Country, r.SourceKind, false); err != nil {
		return Snapshot{}, err
	}
	var raw []byte
	var headRevision int64
	err := tx.QueryRow(ctx, `SELECT p.snapshot,h.revision FROM configuration.supplier_settlement_heads h JOIN configuration.supplier_settlement_policies p ON p.id=h.policy_id AND p.tenant_id=h.tenant_id AND p.country=h.country AND p.source_kind=h.source_kind WHERE h.tenant_id=$1 AND h.country=$2 AND h.source_kind=$3 AND h.active AND p.currency=$4`, r.TenantID, r.Country, r.SourceKind, r.Currency).Scan(&raw, &headRevision)
	if errors.Is(err, pgx.ErrNoRows) {
		return Snapshot{}, ErrUnavailable
	}
	if err != nil {
		return Snapshot{}, err
	}
	var policy Policy
	if json.Unmarshal(raw, &policy) != nil || !validPolicy(policy.PolicyInput, r.Country) || !policy.Active || policy.Revision != headRevision || !id(policy.ID) {
		return Snapshot{}, ErrUnavailable
	}
	var vendorRaw []byte
	var appRevision, reachRevision int64
	now := s.clock().UTC()
	err = tx.QueryRow(ctx, `SELECT g.snapshot,v.revision,g.revision FROM configuration.vendor_geographic_reach g JOIN supply.geographic_vendor_authority v ON v.tenant_id=g.tenant_id AND v.country=g.country AND v.vendor_identity_id=g.vendor_id AND v.status='APPROVED' AND v.verified JOIN identity.supplier_subject_authority i ON i.tenant_id=g.tenant_id::text AND i.id=g.vendor_id::text AND i.is_supplier WHERE g.tenant_id=$1 AND g.country=$2 AND g.vendor_id=$3 AND g.active AND g.valid_until>$4 AND EXISTS(SELECT 1 FROM identity.supplier_subject_authority c WHERE c.tenant_id=$1::text AND c.id=$5 AND c.is_customer) AND identity.participant_is_operational($1::text,$2::text,$3::text) AND identity.participant_is_operational($1::text,$2::text,$5::text)`, r.TenantID, r.Country, r.PayeeID, now, r.CustomerID).Scan(&vendorRaw, &appRevision, &reachRevision)
	if errors.Is(err, pgx.ErrNoRows) {
		return Snapshot{}, ErrUnavailable
	}
	if err != nil {
		return Snapshot{}, err
	}
	var vendor struct {
		VendorID            string    `json:"vendor_id"`
		Tier                string    `json:"tier"`
		ApplicationRevision int64     `json:"application_revision"`
		Revision            int64     `json:"revision"`
		ValidUntil          time.Time `json:"valid_until"`
		Active              bool      `json:"active"`
	}
	if json.Unmarshal(vendorRaw, &vendor) != nil || vendor.VendorID != r.PayeeID || vendor.ApplicationRevision != appRevision || vendor.Revision != reachRevision || !vendor.Active || !vendor.ValidUntil.After(now) || !tierValid(vendor.Tier) {
		return Snapshot{}, ErrUnavailable
	}
	rate := int64(-1)
	var walletRate *int64
	for _, tier := range policy.TierRates {
		if tier.Tier == vendor.Tier {
			rate = tier.CommissionBasisPoints
			if tier.WalletRedemptionBasisPoints != nil {
				v := *tier.WalletRedemptionBasisPoints
				walletRate = &v
			}
		}
	}
	if rate < 0 {
		return Snapshot{}, ErrUnavailable
	}
	commission, err := financial.BasisPoints(r.GrossMinor, rate, true)
	if err != nil || commission > r.GrossMinor {
		return Snapshot{}, ErrInvalid
	}
	v := Snapshot{Version: "supplier-settlement-v1", TenantID: r.TenantID, Country: r.Country, CustomerID: r.CustomerID, SourceKind: r.SourceKind, SourceID: r.SourceID, PayeeID: r.PayeeID, Tier: vendor.Tier, ApplicationRevision: appRevision, VendorReachRevision: reachRevision, VendorAuthority: vendorRaw, Policy: policy, CommissionBasisPoints: rate, GrossMinor: r.GrossMinor, CommissionMinor: commission, TaxMinor: 0, NetMinor: r.GrossMinor - commission, Currency: r.Currency}
	v.WalletRedemptionBasisPoints = walletRate
	v.Fingerprint = hash(v)
	return v, nil
}

// ValidatePurchased verifies immutable purchased terms without repricing from
// the current head or current supplier reach. Later policy changes affect only
// new customer authorizations.
func ValidatePurchased(ctx context.Context, tx pgx.Tx, r Request, v Snapshot) error {
	if ctx == nil || tx == nil || !requestValid(r) || v.Version != "supplier-settlement-v1" || v.TenantID != r.TenantID || v.Country != r.Country || v.CustomerID != r.CustomerID || v.SourceKind != r.SourceKind || v.SourceID != r.SourceID || v.PayeeID != r.PayeeID || v.GrossMinor != r.GrossMinor || v.Currency != r.Currency || v.ApplicationRevision < 1 || v.VendorReachRevision < 1 || !tierValid(v.Tier) || !validPolicy(v.Policy.PolicyInput, r.Country) || !v.Policy.Active {
		return ErrUnavailable
	}
	fp := v.Fingerprint
	v.Fingerprint = ""
	if fp != hash(v) {
		return ErrUnavailable
	}
	rate := int64(-1)
	var walletRate *int64
	for _, t := range v.Policy.TierRates {
		if t.Tier == v.Tier {
			rate = t.CommissionBasisPoints
			walletRate = t.WalletRedemptionBasisPoints
		}
	}
	commission, err := financial.BasisPoints(v.GrossMinor, rate, true)
	if err != nil || rate != v.CommissionBasisPoints || !reflect.DeepEqual(walletRate, v.WalletRedemptionBasisPoints) || commission != v.CommissionMinor || v.TaxMinor != 0 || v.NetMinor != v.GrossMinor-commission {
		return ErrUnavailable
	}
	var stored []byte
	err = tx.QueryRow(ctx, `SELECT snapshot FROM configuration.supplier_settlement_policies WHERE id=$1 AND tenant_id=$2 AND country=$3 AND source_kind=$4 AND currency=$5`, v.Policy.ID, r.TenantID, r.Country, r.SourceKind, r.Currency).Scan(&stored)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrUnavailable
	}
	if err != nil {
		return err
	}
	var policy Policy
	if json.Unmarshal(stored, &policy) != nil || !reflect.DeepEqual(policy, v.Policy) {
		return ErrUnavailable
	}
	return nil
}
