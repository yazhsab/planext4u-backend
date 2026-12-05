package settlementsource

import (
	"context"
	"errors"
	"sort"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/franchise"
)

func storedEntries(ctx context.Context, tx pgx.Tx, s Scope, entries []Entry) (map[string]Entry, error) {
	ids := make([]string, 0, len(entries))
	for _, e := range entries {
		if !id(e.ID) || !id(e.ReferenceID) {
			return nil, ErrIneligible
		}
		ids = append(ids, e.ID)
	}
	rows, err := tx.Query(ctx, `SELECT id::text,reference_id::text,kind,gross_minor,commission_minor,tax_minor,net_minor,currency,calculation_version,source_kind,source_snapshot,source_fingerprint FROM fulfillment.ledger_entries WHERE id=ANY($1::uuid[]) AND tenant_id=$2 AND country=$3 AND account_identity_id=$4`, ids, s.TenantID, s.Country, s.AccountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := map[string]Entry{}
	for rows.Next() {
		var e Entry
		if err = rows.Scan(&e.ID, &e.ReferenceID, &e.Kind, &e.GrossMinor, &e.CommissionMinor, &e.TaxMinor, &e.NetMinor, &e.Currency, &e.CalculationVersion, &e.SourceKind, &e.SourceSnapshot, &e.SourceFingerprint); err != nil {
			return nil, err
		}
		result[e.ID] = e
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

type catalogFact struct {
	Snapshot, Terms, Progress []byte
	Customer                  string
}

func catalogFacts(ctx context.Context, tx pgx.Tx, s Scope, entries []Entry) (map[string]catalogFact, map[franchise.SourceReference]franchise.EarnedSource, error) {
	refs := []franchise.SourceReference{}
	ids := []string{}
	for _, e := range entries {
		if e.SourceKind == SourceCatalog {
			refs = append(refs, franchise.SourceReference{SourceKind: SourceCatalog, SourceID: e.ReferenceID})
			ids = append(ids, e.ReferenceID)
		}
	}
	if len(ids) == 0 {
		return nil, nil, nil
	}
	sort.Strings(ids)
	// One round trip takes all owner locks in deterministic source order. The
	// matching owner trigger holds the exclusive form until its mutation commits.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended('qcommerce-order:'||$1::text||':'||$2::text||':'||source_id,0)) FROM unnest($3::text[]) source_id ORDER BY source_id`, s.TenantID, s.Country, ids); err != nil {
		return nil, nil, err
	}
	rows, err := tx.Query(ctx, `SELECT o.id::text,o.checkout_snapshot,o.customer_identity_id::text,i.authorized_terms,i.progress FROM ordering.settlement_catalog_sources o JOIN commerce.settlement_purchase_authority i ON i.tenant_id=o.tenant_id AND i.country=o.country AND i.customer_identity_id=o.customer_identity_id AND i.progress->>'order_id'=o.id::text WHERE o.id=ANY($1::uuid[]) AND o.tenant_id=$2 AND o.country=$3`, ids, s.TenantID, s.Country)
	if err != nil {
		return nil, nil, err
	}
	result := map[string]catalogFact{}
	duplicate := false
	for rows.Next() {
		var id string
		var fact catalogFact
		if err = rows.Scan(&id, &fact.Snapshot, &fact.Customer, &fact.Terms, &fact.Progress); err != nil {
			rows.Close()
			return nil, nil, err
		}
		if _, ok := result[id]; ok {
			duplicate = true
		}
		result[id] = fact
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, nil, err
	}
	if duplicate || len(result) != len(ids) {
		return nil, nil, ErrIneligible
	}
	facts, err := franchise.ValidateEarnedSources(ctx, tx, s.TenantID, s.Country, refs)
	if errors.Is(err, franchise.ErrIncomplete) || errors.Is(err, franchise.ErrInvalid) {
		return nil, nil, ErrIneligible
	}
	if err != nil {
		return nil, nil, err
	}
	return result, facts, nil
}
