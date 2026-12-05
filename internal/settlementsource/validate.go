package settlementsource

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"sort"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/financial"
	"github.com/yazhsab/planext4u-backend/internal/franchise"
	"github.com/yazhsab/planext4u-backend/internal/order"
)

func canonical(raw []byte) ([]byte, error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		return nil, err
	}
	if d.Decode(new(any)) != io.EOF {
		return nil, ErrInvalid
	}
	return json.Marshal(v)
}
func fingerprint(v any) string {
	raw, _ := json.Marshal(v)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
func sameJSON(a, b []byte) bool {
	x, e := canonical(a)
	y, f := canonical(b)
	return e == nil && f == nil && bytes.Equal(x, y)
}
func id(v string) bool { x, e := uuid.Parse(v); return e == nil && x.String() == v && x != uuid.Nil }
func scopeValid(s Scope) bool {
	return id(s.TenantID) && id(s.AccountID) && (s.Country == "IN" || s.Country == "NG") && (s.ApplicationRole == "VENDOR" || s.ApplicationRole == "RIDER")
}

// Validate checks current earned authority in the transaction which reserves or
// dispatches the recipient's cash. It does not approve unsupported manual ledger
// seeds, infer historic commercial rates, or subtract previously paid money.
func Validate(ctx context.Context, tx pgx.Tx, scope Scope, entries []Entry) (Snapshot, error) {
	if ctx == nil || tx == nil || !scopeValid(scope) || len(entries) < 1 || len(entries) > 500 {
		return Snapshot{}, ErrInvalid
	}
	ordered := append([]Entry(nil), entries...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].ID < ordered[j].ID })
	var total int64
	currency := ""
	seen := map[string]bool{}
	authorities := make([]any, 0, len(ordered))
	stored, err := storedEntries(ctx, tx, scope, ordered)
	if err != nil {
		return Snapshot{}, err
	}
	for _, e := range ordered {
		key := e.SourceKind + ":" + e.ReferenceID
		if seen[key] || !sameEntry(stored[e.ID], e) {
			return Snapshot{}, ErrIneligible
		}
		raw, er := canonical(e.SourceSnapshot)
		if er != nil || fingerprint(json.RawMessage(raw)) != e.SourceFingerprint {
			return Snapshot{}, ErrIneligible
		}
		seen[key] = true
		if !(scope.ApplicationRole == "VENDOR" && (e.SourceKind == SourceCatalog || e.SourceKind == SourceFood || e.SourceKind == SourceBooking)) && !(scope.ApplicationRole == "RIDER" && e.SourceKind == SourceRiderTask) {
			return Snapshot{}, ErrIneligible
		}
	}
	catalog, tender, err := catalogFacts(ctx, tx, scope, ordered)
	if err != nil {
		return Snapshot{}, err
	}
	suppliers, supplierTender, err := supplierFacts(ctx, tx, scope, ordered)
	if err != nil {
		return Snapshot{}, err
	}
	seen = map[string]bool{}
	for _, entry := range ordered {
		key := entry.SourceKind + ":" + entry.ReferenceID
		if !id(entry.ID) || !id(entry.ReferenceID) || seen[key] || entry.GrossMinor <= 0 || entry.GrossMinor > financial.MaxSafeMinor || entry.CommissionMinor < 0 || entry.TaxMinor < 0 || entry.NetMinor <= 0 || entry.CommissionMinor > entry.GrossMinor || entry.TaxMinor > entry.GrossMinor-entry.CommissionMinor || entry.NetMinor != entry.GrossMinor-entry.CommissionMinor-entry.TaxMinor {
			return Snapshot{}, ErrIneligible
		}
		seen[key] = true
		if entry.Currency != map[string]string{"IN": "INR", "NG": "NGN"}[scope.Country] || currency != "" && currency != entry.Currency {
			return Snapshot{}, ErrIneligible
		}
		currency = entry.Currency
		// Do not accept a caller's altered copy of a ledger entry. Source metadata
		// is immutable at the owning ledger, but still needs independent proof.
		raw, err := canonical(entry.SourceSnapshot)
		if err != nil || fingerprint(json.RawMessage(raw)) != entry.SourceFingerprint {
			return Snapshot{}, ErrIneligible
		}
		var authority any
		switch {
		case scope.ApplicationRole == "VENDOR" && entry.SourceKind == SourceCatalog:
			authority, err = validateCatalog(scope, entry, catalog[entry.ReferenceID], tender[franchise.SourceReference{SourceKind: SourceCatalog, SourceID: entry.ReferenceID}])
		case scope.ApplicationRole == "RIDER" && entry.SourceKind == SourceRiderTask:
			authority, err = validateRider(ctx, tx, scope, entry)
		case scope.ApplicationRole == "VENDOR" && (entry.SourceKind == SourceFood || entry.SourceKind == SourceBooking):
			authority, err = validateSupplier(ctx, tx, scope, entry, suppliers[entry.SourceKind+":"+entry.ReferenceID], supplierTender[franchise.SourceReference{SourceKind: entry.SourceKind, SourceID: entry.ReferenceID}])
		default:
			return Snapshot{}, ErrIneligible
		}
		if err != nil {
			return Snapshot{}, err
		}
		if total > financial.MaxSafeMinor-entry.NetMinor {
			return Snapshot{}, ErrIneligible
		}
		total += entry.NetMinor
		authorities = append(authorities, map[string]any{"ledger_id": entry.ID, "source_kind": entry.SourceKind, "reference_id": entry.ReferenceID, "gross_minor": entry.GrossMinor, "commission_minor": entry.CommissionMinor, "tax_minor": entry.TaxMinor, "net_minor": entry.NetMinor, "currency": entry.Currency, "calculation_version": entry.CalculationVersion, "source_fingerprint": entry.SourceFingerprint, "authority": authority})
	}
	return Snapshot{Fingerprint: fingerprint(map[string]any{"version": "verified-settlement-source-v1", "scope": scope, "entries": authorities}), AmountMinor: total, Currency: currency}, nil
}
func sameEntry(a, b Entry) bool {
	return a.ID == b.ID && a.ReferenceID == b.ReferenceID && a.Kind == b.Kind && a.GrossMinor == b.GrossMinor && a.CommissionMinor == b.CommissionMinor && a.TaxMinor == b.TaxMinor && a.NetMinor == b.NetMinor && a.Currency == b.Currency && a.CalculationVersion == b.CalculationVersion && a.SourceKind == b.SourceKind && a.SourceFingerprint == b.SourceFingerprint && sameJSON(a.SourceSnapshot, b.SourceSnapshot)
}

func validateCatalog(s Scope, e Entry, original catalogFact, tender franchise.EarnedSource) (any, error) {
	if e.Kind != "VENDOR_ORDER_SETTLEMENT" {
		return nil, ErrIneligible
	}
	var saved struct {
		Checkout    order.CheckoutSnapshot `json:"order_checkout"`
		VendorID    string                 `json:"vendor_id"`
		ReferenceID string                 `json:"reference_id"`
		AccountID   string                 `json:"account_id"`
		Role        string                 `json:"application_role"`
		Kind        string                 `json:"source_kind"`
	}
	if json.Unmarshal(e.SourceSnapshot, &saved) != nil || saved.VendorID != s.AccountID || saved.ReferenceID != e.ReferenceID || saved.AccountID != s.AccountID || saved.Role != s.ApplicationRole || saved.Kind != SourceCatalog {
		return nil, ErrIneligible
	}
	encoded, _ := json.Marshal(saved.Checkout)
	if !sameJSON(encoded, original.Snapshot) || !purchasedCatalogMatches(s, original.Customer, e.ReferenceID, saved.Checkout, original.Terms, original.Progress) {
		return nil, ErrIneligible
	}
	gross, commission, tax, ok := catalogAmounts(saved.Checkout, s.AccountID)
	if !ok || e.GrossMinor != gross || e.CommissionMinor != commission || e.TaxMinor != tax || e.CalculationVersion != "order:"+saved.Checkout.PricingPolicyVersion+":"+saved.Checkout.CommercialPolicyVersion {
		return nil, ErrIneligible
	}
	return map[string]any{"purchased_terms": json.RawMessage(original.Terms), "tender": tender.Authority}, nil
}

func catalogAmounts(s order.CheckoutSnapshot, vendor string) (gross, commission, tax int64, ok bool) {
	// The PRD has inclusive product tax and supplier payable = final less
	// commission. A legacy snapshot has no original withholding policy evidence.
	if s.CommercialPolicyVersion != financial.Version || s.ProductTaxTreatment != "INCLUSIVE" {
		return 0, 0, 0, false
	}
	for _, l := range s.Lines {
		if l.VendorID != vendor {
			continue
		}
		if l.LineTotal.Currency != s.Total.Currency || l.LineTotal.AmountMinor < 0 || l.LineTotal.AmountMinor > financial.MaxSafeMinor || l.DiscountMinor < 0 || l.DiscountMinor > l.LineTotal.AmountMinor || l.TaxMinor != 0 || l.CommissionMinor < 0 {
			return 0, 0, 0, false
		}
		var err error
		gross, err = financial.Add(gross, l.LineTotal.AmountMinor-l.DiscountMinor)
		if err != nil || gross > financial.MaxSafeMinor {
			return 0, 0, 0, false
		}
		commission, err = financial.Add(commission, l.CommissionMinor)
		if err != nil {
			return 0, 0, 0, false
		}
	}
	if gross <= 0 || commission > gross {
		return 0, 0, 0, false
	}
	tax, err := financial.SupplierWithholding(s.CommercialPolicyVersion, commission, 0)
	return gross, commission, tax, err == nil && tax <= gross-commission
}
