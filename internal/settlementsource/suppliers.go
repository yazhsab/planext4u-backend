package settlementsource

import (
	"context"
	"encoding/json"
	"errors"
	"sort"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/franchise"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"github.com/yazhsab/planext4u-backend/internal/purchasetender"
	"github.com/yazhsab/planext4u-backend/internal/supplierterms"
)

type supplierFact struct {
	Customer                   string
	Purchased, Terms, Progress []byte
}

func supplierFacts(ctx context.Context, tx pgx.Tx, s Scope, entries []Entry) (map[string]supplierFact, map[franchise.SourceReference]franchise.EarnedSource, error) {
	refs := []franchise.SourceReference{}
	keys := []string{}
	for _, e := range entries {
		if e.SourceKind == SourceFood || e.SourceKind == SourceBooking {
			refs = append(refs, franchise.SourceReference{SourceKind: e.SourceKind, SourceID: e.ReferenceID})
			keys = append(keys, e.SourceKind+":"+e.ReferenceID)
		}
	}
	if len(keys) == 0 {
		return nil, nil, nil
	}
	sort.Strings(keys)
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended('supplier-source:'||$1::text||':'||$2::text||':'||source_id,0)) FROM unnest($3::text[]) source_id ORDER BY source_id`, s.TenantID, s.Country, keys); err != nil {
		return nil, nil, err
	}
	rows, err := tx.Query(ctx, `WITH sources AS(SELECT 'FOOD'::text kind,* FROM food.settlement_sources WHERE tenant_id=$1 AND country=$2 UNION ALL SELECT 'BOOKING'::text kind,* FROM booking.settlement_sources WHERE tenant_id=$1 AND country=$2) SELECT kind||':'||id::text,customer_identity_id::text,purchased_source,authorized_terms,progress FROM sources WHERE kind||':'||id::text=ANY($3::text[])`, s.TenantID, s.Country, keys)
	if err != nil {
		return nil, nil, err
	}
	result := map[string]supplierFact{}
	duplicate := false
	for rows.Next() {
		var key string
		var f supplierFact
		if err = rows.Scan(&key, &f.Customer, &f.Purchased, &f.Terms, &f.Progress); err != nil {
			rows.Close()
			return nil, nil, err
		}
		if _, ok := result[key]; ok {
			duplicate = true
		}
		result[key] = f
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, nil, err
	}
	if duplicate || len(result) != len(keys) {
		return nil, nil, ErrIneligible
	}
	tender, err := franchise.ValidateEarnedSources(ctx, tx, s.TenantID, s.Country, refs)
	if errors.Is(err, franchise.ErrIncomplete) || errors.Is(err, franchise.ErrInvalid) {
		return nil, nil, ErrIneligible
	}
	return result, tender, err
}

func purchasedSupplier(ctx context.Context, tx pgx.Tx, s Scope, kind, id string, f supplierFact) (supplierterms.Snapshot, error) {
	var original struct{ Supplier *supplierterms.Snapshot }
	if json.Unmarshal(f.Terms, &original) != nil || original.Supplier == nil {
		return supplierterms.Snapshot{}, ErrIneligible
	}
	v := *original.Supplier
	if v.PayeeID != s.AccountID || v.CustomerID != f.Customer || v.SourceID != id || v.SourceKind != kind || v.TenantID != s.TenantID || v.Country != s.Country {
		return v, ErrIneligible
	}
	var purchased map[string]json.RawMessage
	var terms map[string]json.RawMessage
	var progress map[string]json.RawMessage
	if json.Unmarshal(f.Purchased, &purchased) != nil || json.Unmarshal(f.Terms, &terms) != nil || json.Unmarshal(f.Progress, &progress) != nil {
		return v, ErrIneligible
	}
	var originalID string
	if json.Unmarshal(terms["ID"], &originalID) != nil || originalID != id || !sameJSON(progress["PaymentID"], purchased["payment_id"]) {
		return v, ErrIneligible
	}
	var gross order.Money
	if kind == SourceFood {
		var tenant, country, customer, method string
		if json.Unmarshal(terms["TenantID"], &tenant) != nil || json.Unmarshal(terms["Country"], &country) != nil || json.Unmarshal(terms["CustomerID"], &customer) != nil || json.Unmarshal(terms["Method"], &method) != nil || tenant != s.TenantID || country != s.Country || customer != f.Customer {
			return v, ErrIneligible
		}
		var cart map[string]json.RawMessage
		if json.Unmarshal(terms["Cart"], &cart) != nil {
			return v, ErrIneligible
		}
		var restaurant map[string]json.RawMessage
		if json.Unmarshal(cart["restaurant"], &restaurant) != nil || !sameJSON(restaurant["id"], purchased["restaurant_id"]) {
			return v, ErrIneligible
		}
		for _, key := range []string{"lines", "subtotal", "delivery_fee", "tax", "total", "pricing_version"} {
			if !sameJSON(cart[key], purchased[key]) {
				return v, ErrIneligible
			}
		}
		methodRaw, _ := json.Marshal(method)
		if !sameJSON(methodRaw, purchased["payment_method"]) || json.Unmarshal(purchased["subtotal"], &gross) != nil {
			return v, ErrIneligible
		}
		if raw, exists := terms["Tender"]; exists {
			var total order.Money
			var originalPoints int64
			if json.Unmarshal(purchased["total"], &total) != nil || json.Unmarshal(terms["WalletPoints"], &originalPoints) != nil || !purchasedTenderMatches(raw, total, gross.AmountMinor, v, method, originalPoints, nil) {
				return v, ErrIneligible
			}
		}
	} else if kind == SourceBooking {
		var scope struct{ TenantID, Country, CustomerID string }
		if json.Unmarshal(terms["Scope"], &scope) != nil || scope.TenantID != s.TenantID || scope.Country != s.Country || scope.CustomerID != f.Customer {
			return v, ErrIneligible
		}
		var offering map[string]json.RawMessage
		var request map[string]json.RawMessage
		if json.Unmarshal(terms["Offering"], &offering) != nil || json.Unmarshal(terms["Request"], &request) != nil || !sameJSON(terms["Offering"], purchased["offering"]) || !sameJSON(offering["price"], purchased["price"]) || !sameJSON(terms["Amount"], purchased["amount"]) || !sameJSON(request["payment_method"], purchased["payment_method"]) {
			return v, ErrIneligible
		}
		payee, _ := json.Marshal(s.AccountID)
		if !sameJSON(payee, purchased["provider_id"]) || !sameJSON(payee, offering["provider_id"]) || json.Unmarshal(purchased["price"], &gross) != nil {
			return v, ErrIneligible
		}
		if raw, exists := terms["Tender"]; exists {
			var due order.Money
			var originalRequest struct {
				PaymentMethod   string `json:"payment_method"`
				WalletPoints    int64  `json:"wallet_points"`
				CashWalletMinor int64  `json:"cash_wallet_minor"`
			}
			var policy struct{ WalletPointValueMinor int64 }
			var plan purchasetender.Plan
			if json.Unmarshal(terms["Amount"], &due) != nil || json.Unmarshal(terms["Request"], &originalRequest) != nil || json.Unmarshal(terms["Policy"], &policy) != nil || json.Unmarshal(raw, &plan) != nil || plan.CashWalletApplied.AmountMinor != originalRequest.CashWalletMinor || !purchasedTenderMatches(raw, due, due.AmountMinor, v, originalRequest.PaymentMethod, originalRequest.WalletPoints, &policy.WalletPointValueMinor) {
				return v, ErrIneligible
			}
		}
	} else {
		return v, ErrIneligible
	}
	err := supplierterms.ValidatePurchased(ctx, tx, supplierterms.Request{TenantID: s.TenantID, Country: s.Country, CustomerID: f.Customer, SourceKind: kind, SourceID: id, PayeeID: s.AccountID, Currency: gross.Currency, GrossMinor: gross.AmountMinor}, v)
	if errors.Is(err, supplierterms.ErrUnavailable) || errors.Is(err, supplierterms.ErrInvalid) {
		return v, ErrIneligible
	}
	return v, err
}

// A supplier's service price and its customer's deposit are separate values.
// Only the originally consented due-now plan can explain the initial receipts;
// the independent earned-source check still requires any unpaid final balance.
// Absence of a historical plan preserves legacy authority. A present malformed
// or null plan must fail rather than fall back to a current conversion policy.
func purchasedTenderMatches(raw json.RawMessage, due order.Money, capBasis int64, supplier supplierterms.Snapshot, method string, points int64, pointValue *int64) bool {
	var plan purchasetender.Plan
	if json.Unmarshal(raw, &plan) != nil || plan.Validate() != nil {
		return false
	}
	return plan.Gross.AmountMinor == due.AmountMinor && plan.Gross.Currency == due.Currency &&
		plan.CapBasisMinor == capBasis && plan.VendorTier == supplier.Tier &&
		string(plan.PaymentMethod) == method && plan.WalletPoints == points &&
		sameOptionalRate(plan.WalletRedemptionBasisPoints, supplier.WalletRedemptionBasisPoints) &&
		(pointValue == nil || plan.PointValueMinor == *pointValue)
}

func sameOptionalRate(a, b *int64) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

func supplierKind(kind string) string {
	return map[string]string{SourceFood: "VENDOR_FOOD_SETTLEMENT", SourceBooking: "VENDOR_SERVICE_SETTLEMENT"}[kind]
}
func supplierMetadata(s Scope, reference, kind string, v supplierterms.Snapshot) []byte {
	raw, _ := json.Marshal(map[string]any{"supplier_terms": v, "reference_id": reference, "account_id": s.AccountID, "application_role": "VENDOR", "source_kind": kind})
	normalized, _ := canonical(raw)
	return normalized
}

// LoadSupplierPayable produces exact new payable metadata from the owning
// source. It is intended for durable ledger creation/recovery; callers cannot
// choose gross, commission, payee or a current-policy replacement.
func LoadSupplierPayable(ctx context.Context, tx pgx.Tx, s Scope, kind, reference string) (Entry, error) {
	if ctx == nil || tx == nil || !scopeValid(s) || s.ApplicationRole != "VENDOR" || !id(reference) || (supplierKind(kind) == "" && kind != SourceCatalog) {
		return Entry{}, ErrInvalid
	}
	if kind == SourceCatalog {
		return loadCatalogPayable(ctx, tx, s, reference)
	}
	facts, _, err := supplierFacts(ctx, tx, s, []Entry{{SourceKind: kind, ReferenceID: reference}})
	if err != nil {
		return Entry{}, err
	}
	v, err := purchasedSupplier(ctx, tx, s, kind, reference, facts[kind+":"+reference])
	if err != nil {
		return Entry{}, err
	}
	metadata := supplierMetadata(s, reference, kind, v)
	return Entry{ReferenceID: reference, Kind: supplierKind(kind), GrossMinor: v.GrossMinor, CommissionMinor: v.CommissionMinor, TaxMinor: v.TaxMinor, NetMinor: v.NetMinor, Currency: v.Currency, CalculationVersion: "supplier:" + v.Version + ":" + v.Policy.Version, SourceKind: kind, SourceSnapshot: metadata, SourceFingerprint: fingerprint(json.RawMessage(metadata))}, nil
}

func validateSupplier(ctx context.Context, tx pgx.Tx, s Scope, e Entry, f supplierFact, tender franchise.EarnedSource) (any, error) {
	v, err := purchasedSupplier(ctx, tx, s, e.SourceKind, e.ReferenceID, f)
	if err != nil {
		return nil, err
	}
	if e.Kind != supplierKind(e.SourceKind) || e.GrossMinor != v.GrossMinor || e.CommissionMinor != v.CommissionMinor || e.TaxMinor != v.TaxMinor || e.NetMinor != v.NetMinor || e.Currency != v.Currency || e.CalculationVersion != "supplier:"+v.Version+":"+v.Policy.Version || !sameJSON(e.SourceSnapshot, supplierMetadata(s, e.ReferenceID, e.SourceKind, v)) {
		return nil, ErrIneligible
	}
	return map[string]any{"purchased_supplier": v, "tender": tender.Authority}, nil
}
