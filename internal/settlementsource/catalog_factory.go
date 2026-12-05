package settlementsource

import (
	"context"
	"encoding/json"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/franchise"
	"github.com/yazhsab/planext4u-backend/internal/order"
)

func loadCatalogPayable(ctx context.Context, tx pgx.Tx, s Scope, reference string) (Entry, error) {
	facts, tender, err := catalogFacts(ctx, tx, s, []Entry{{SourceKind: SourceCatalog, ReferenceID: reference}})
	if err != nil {
		return Entry{}, err
	}
	var snapshot order.CheckoutSnapshot
	if json.Unmarshal(facts[reference].Snapshot, &snapshot) != nil {
		return Entry{}, ErrIneligible
	}
	gross, commission, tax, ok := catalogAmounts(snapshot, s.AccountID)
	if !ok {
		return Entry{}, ErrIneligible
	}
	raw, _ := json.Marshal(map[string]any{"order_checkout": snapshot, "vendor_id": s.AccountID, "reference_id": reference, "account_id": s.AccountID, "application_role": "VENDOR", "source_kind": SourceCatalog})
	metadata, _ := canonical(raw)
	e := Entry{ReferenceID: reference, Kind: "VENDOR_ORDER_SETTLEMENT", GrossMinor: gross, CommissionMinor: commission, TaxMinor: tax, NetMinor: gross - commission - tax, Currency: snapshot.Total.Currency, CalculationVersion: "order:" + snapshot.PricingPolicyVersion + ":" + snapshot.CommercialPolicyVersion, SourceKind: SourceCatalog, SourceSnapshot: metadata, SourceFingerprint: fingerprint(json.RawMessage(metadata))}
	_, err = validateCatalog(s, e, facts[reference], tender[franchise.SourceReference{SourceKind: SourceCatalog, SourceID: reference}])
	if err != nil {
		return Entry{}, err
	}
	return e, nil
}
