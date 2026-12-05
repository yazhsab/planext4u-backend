package franchise

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/catalogpurchase"
	"github.com/yazhsab/planext4u-backend/internal/financial"
	"github.com/yazhsab/planext4u-backend/internal/order"
)

type retainedQuerier interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}

type retainedProof struct {
	Version           string            `json:"version"`
	SourceID          string            `json:"source_id"`
	CustomerID        string            `json:"customer_id"`
	PurchaseHash      string            `json:"purchase_hash"`
	OriginalAuthority json.RawMessage   `json:"original_authority"`
	OriginalRevenue   int64             `json:"original_revenue_minor"`
	ReturnedMinor     int64             `json:"returned_minor"`
	Currency          string            `json:"currency"`
	CompletedAt       time.Time         `json:"completed_at"`
	Returns           []retainedReceipt `json:"returns"`
}

type retainedReceipt struct {
	ID              string                 `json:"id"`
	Sequence        int64                  `json:"sequence"`
	Lines           []order.ReturnLine     `json:"lines"`
	Allocation      order.ReturnAllocation `json:"allocation"`
	CompensatedAt   time.Time              `json:"compensated_at"`
	RefundReference string                 `json:"refund_reference"`
	ProviderReceipt string                 `json:"provider_receipt,omitempty"`
	PointReceipt    string                 `json:"point_receipt,omitempty"`
	CashReceipt     string                 `json:"cash_receipt,omitempty"`
}

func retainedDigest(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// Original cost approval proves that this exact purchased tender was fully
// earned before returns. Current receipts below independently prove every
// later reversal; a mutable REFUNDED source status cannot manufacture revenue.
func readRetainedProof(ctx context.Context, q retainedQuerier, tenant, country, id string) (retainedProof, int64, string, error) {
	v := retainedProof{Version: retainedVersion, SourceID: id, Returns: []retainedReceipt{}}
	var snapRaw, terms, progress, baseline []byte
	var status, micro string
	var costRevision int64
	var completed *time.Time
	err := q.QueryRow(ctx, `SELECT o.customer_identity_id::text,o.status,o.checkout_snapshot,o.completed_at,c.revision,c.micro_center_id::text,
 COALESCE((SELECT a.original_authority FROM fulfillment.franchise_retained_cost_authorities a WHERE a.tenant_id=c.tenant_id AND a.country=c.country AND a.order_id=c.order_id ORDER BY a.revision LIMIT 1),c.source_snapshot)
 FROM ordering.retained_catalog_sources o JOIN fulfillment.franchise_costs c ON c.tenant_id=o.tenant_id AND c.country=o.country AND c.source_kind='CATALOG' AND c.order_id=o.id
 WHERE o.tenant_id=$1 AND o.country=$2 AND o.id=$3`, tenant, country, id).Scan(&v.CustomerID, &status, &snapRaw, &completed, &costRevision, &micro, &baseline)
	if errors.Is(err, pgx.ErrNoRows) {
		return v, 0, "", fmt.Errorf("original approved source is absent: %w", ErrIncomplete)
	}
	if err != nil {
		return v, 0, "", err
	}
	if completed == nil || (status != "COMPLETED" && status != "REFUNDED" && status != "RETURN_REJECTED") {
		return v, 0, "", fmt.Errorf("completed source state is unavailable: %w", ErrIncomplete)
	}
	var snap order.CheckoutSnapshot
	if json.Unmarshal(snapRaw, &snap) != nil || snap.CheckoutReference == "" || snap.CommercialPolicyVersion != financial.Version {
		return v, 0, "", fmt.Errorf("purchased snapshot is invalid: %w", ErrIncomplete)
	}
	var purchaseCount int
	err = q.QueryRow(ctx, `SELECT authorized_terms,progress,count(*) OVER() FROM commerce.settlement_purchase_authority WHERE tenant_id=$1 AND country=$2 AND customer_identity_id=$3 AND progress->>'order_id'=$4`, tenant, country, v.CustomerID, id).Scan(&terms, &progress, &purchaseCount)
	if errors.Is(err, pgx.ErrNoRows) {
		return v, 0, "", fmt.Errorf("durable customer authorization is absent: %w", ErrIncomplete)
	}
	if err != nil {
		return v, 0, "", err
	}
	if purchaseCount != 1 || !catalogpurchase.Matches(catalogpurchase.Scope{TenantID: tenant, Country: country, CustomerID: v.CustomerID}, id, snap, terms, progress) {
		return v, 0, "", fmt.Errorf("purchased snapshot differs from original authorization: %w", ErrIncomplete)
	}
	var original struct {
		Version        string      `json:"recognition_version"`
		CompletedEpoch json.Number `json:"completed_epoch"`
		Kind           string      `json:"source_kind"`
		ID             string      `json:"source_id"`
		Customer       string      `json:"customer_id"`
		Currency       string      `json:"currency"`
		Postal         string      `json:"postal_code"`
		Revenue        int64       `json:"revenue_minor"`
		PaymentID      string      `json:"payment_id"`
		PaymentMinor   int64       `json:"payment_minor"`
		Method         string      `json:"payment_method"`
		Reference      string      `json:"payment_reference"`
		PointsID       string      `json:"wallet_debit_id"`
		Points         int64       `json:"wallet_points"`
		PointMinor     int64       `json:"wallet_tender_minor"`
		CashID         string      `json:"cash_debit_id"`
		CashMinor      int64       `json:"cash_tender_minor"`
		CashReference  string      `json:"cash_reference"`
	}
	if json.Unmarshal(baseline, &original) != nil || original.Version != "earned-revenue-v1" || original.Kind != SourceCatalog || original.ID != id || original.Customer != v.CustomerID || original.Currency != snap.Total.Currency || original.Postal != snap.Address.PostalCode || original.PaymentID != snap.PaymentID || original.PaymentMinor != snap.Total.AmountMinor || original.Method != snap.PaymentMethod || original.Reference != snap.CheckoutReference || original.PointMinor != snap.WalletApplied.AmountMinor {
		return v, 0, "", fmt.Errorf("original earned receipt authority differs: %w", ErrIncomplete)
	}
	epoch, ok := new(big.Rat).SetString(original.CompletedEpoch.String())
	expectedEpoch := new(big.Rat).SetInt64(completed.UnixMicro())
	expectedEpoch.Quo(expectedEpoch, big.NewRat(1000000, 1))
	if !ok || epoch.Cmp(expectedEpoch) != 0 {
		return v, 0, "", fmt.Errorf("completion timestamp differs: %w", ErrIncomplete)
	}
	cash := int64(0)
	if snap.CashTender != nil {
		cash = snap.CashTender.Amount.AmountMinor
		if original.CashID != snap.CashTender.DebitID || original.CashMinor != cash || original.CashReference != snap.CheckoutReference {
			return v, 0, "", fmt.Errorf("original cash receipt differs: %w", ErrIncomplete)
		}
	} else if original.CashID != "" || original.CashMinor != 0 {
		return v, 0, "", fmt.Errorf("unexpected original cash receipt: %w", ErrIncomplete)
	}
	gross, e := signedAdd(snap.Total.AmountMinor, snap.WalletApplied.AmountMinor)
	if e == nil {
		gross, e = signedAdd(gross, cash)
	}
	if e != nil || gross != original.Revenue || original.Points < 0 || original.PointMinor < 0 || (original.Points > 0 && (snap.WalletPointValueMinor <= 0 || original.Points > financial.MaxSafeMinor/snap.WalletPointValueMinor || original.Points*snap.WalletPointValueMinor != original.PointMinor || !validID(original.PointsID))) || (original.Points == 0 && (original.PointMinor != 0 || original.PointsID != "")) {
		return v, 0, "", fmt.Errorf("original tender does not conserve revenue: %w", ErrIncomplete)
	}
	var purchasedProgress struct {
		WalletDebitID string `json:"wallet_debit_id"`
	}
	if json.Unmarshal(progress, &purchasedProgress) != nil || purchasedProgress.WalletDebitID != original.PointsID {
		return v, 0, "", fmt.Errorf("original point debit differs from purchased progress: %w", ErrIncomplete)
	}
	v.OriginalRevenue, v.Currency, v.CompletedAt, v.OriginalAuthority = gross, snap.Total.Currency, *completed, baseline
	v.PurchaseHash = retainedDigest(struct {
		Snapshot        order.CheckoutSnapshot
		Terms, Progress json.RawMessage
	}{snap, terms, progress})
	rows, err := q.Query(ctx, `SELECT id::text,status,lines,refund_amount_minor,currency,COALESCE(refund_reference,''),source_sequence,created_at,updated_at,compensation_completed_at FROM ordering.retained_return_sources WHERE tenant_id=$1 AND country=$2 AND customer_identity_id=$3 AND order_id=$4 ORDER BY source_sequence NULLS FIRST,id LIMIT 1001`, tenant, country, v.CustomerID, id)
	if err != nil {
		return v, 0, "", err
	}
	cases := []order.ReturnCase{}
	for rows.Next() {
		var c order.ReturnCase
		var raw []byte
		var sequence *int64
		var compensated *time.Time
		if err = rows.Scan(&c.ID, &c.Status, &raw, &c.RefundAmount.AmountMinor, &c.RefundAmount.Currency, &c.RefundReference, &sequence, &c.CreatedAt, &c.UpdatedAt, &compensated); err != nil {
			rows.Close()
			return v, 0, "", err
		}
		if c.Status == order.StatusReturnRejected {
			continue
		}
		if sequence == nil || *sequence < 1 || compensated == nil || c.Status != order.StatusRefunded || c.RefundReference == "" || json.Unmarshal(raw, &c.Lines) != nil {
			rows.Close()
			return v, 0, "", fmt.Errorf("return sequence or completed compensation is missing: %w", ErrIncomplete)
		}
		cases = append(cases, c)
		v.Returns = append(v.Returns, retainedReceipt{ID: c.ID, Sequence: *sequence, Lines: c.Lines, CompensatedAt: *compensated, RefundReference: c.RefundReference})
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return v, 0, "", err
	}
	allocations, err := order.VerifiedReturnAllocations(snap, cases)
	if err != nil || len(cases) > 1000 {
		return v, 0, "", fmt.Errorf("original cumulative return allocation is invalid: %w", ErrIncomplete)
	}
	for i, a := range allocations {
		v.Returns[i].Allocation = a
		v.ReturnedMinor, e = signedAdd(v.ReturnedMinor, a.Amount.AmountMinor)
		if e != nil {
			return v, 0, "", e
		}
	}
	if v.ReturnedMinor > gross {
		return v, 0, "", fmt.Errorf("returned gross exceeds purchased gross: %w", ErrIncomplete)
	}
	if err = retainedPaymentProof(ctx, q, tenant, country, v.CustomerID, snap, &v); err != nil {
		return v, 0, "", fmt.Errorf("provider return receipts: %w", err)
	}
	if err = retainedPointsProof(ctx, q, tenant, country, v.CustomerID, original.PointsID, original.Points, snap.CheckoutReference, &v); err != nil {
		return v, 0, "", fmt.Errorf("points return receipts: %w", err)
	}
	if err = retainedCashProof(ctx, q, tenant, country, v.CustomerID, original.CashID, cash, snap.CheckoutReference, &v); err != nil {
		return v, 0, "", fmt.Errorf("cash return receipts: %w", err)
	}
	for _, r := range v.Returns {
		if r.Allocation.ProviderMinor == 0 && r.RefundReference != r.PointReceipt && r.RefundReference != r.CashReceipt && !(r.Allocation.Amount.AmountMinor == 0 && r.RefundReference == "refund-wallet-"+r.ID) {
			return v, 0, "", fmt.Errorf("completed return reference differs from tender receipts: %w", ErrIncomplete)
		}
	}
	return v, costRevision, micro, nil
}

func retainedPaymentProof(ctx context.Context, q retainedQuerier, tenant, country, customer string, snap order.CheckoutSnapshot, v *retainedProof) error {
	var buyer, reference, method, status, currency string
	var amount, collected int64
	var refund *int64
	var unresolved bool
	err := q.QueryRow(ctx, `SELECT customer_identity_id::text,order_reference,method,status,amount_minor,currency,COALESCE(cod_collected_minor,0),refund_amount_minor,has_unresolved_exception FROM payment.retained_payment_sources WHERE tenant_id=$1 AND country=$2 AND id=$3`, tenant, country, snap.PaymentID).Scan(&buyer, &reference, &method, &status, &amount, &currency, &collected, &refund, &unresolved)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrIncomplete
	}
	if err != nil {
		return err
	}
	if buyer != customer || reference != snap.CheckoutReference || method != snap.PaymentMethod || amount != snap.Total.AmountMinor || currency != v.Currency || unresolved || (status != "CAPTURED" && status != "RECONCILED" && status != "REFUNDED") || (method == "COD" && collected != amount) {
		return ErrIncomplete
	}
	expected := map[string]int{}
	total := int64(0)
	for i, r := range v.Returns {
		if r.Allocation.ProviderMinor > 0 {
			expected["return-"+r.ID] = i
			var e error
			total, e = signedAdd(total, r.Allocation.ProviderMinor)
			if e != nil {
				return e
			}
		}
	}
	rows, err := q.Query(ctx, `SELECT id::text,tenant_id::text,country,customer_identity_id::text,allocation_id,amount_minor,currency,status,COALESCE(provider_refund_reference,'') FROM payment.retained_refund_receipts WHERE payment_id=$1 ORDER BY id`, snap.PaymentID)
	if err != nil {
		return err
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var id, t, c, b, key, cur, st, ref string
		var minor int64
		if err = rows.Scan(&id, &t, &c, &b, &key, &minor, &cur, &st, &ref); err != nil {
			return err
		}
		i, ok := expected[key]
		if !ok || v.Returns[i].ProviderReceipt != "" || t != tenant || c != country || b != customer || minor != v.Returns[i].Allocation.ProviderMinor || cur != v.Currency || st != "REFUNDED" || ref == "" || ref != v.Returns[i].RefundReference {
			return ErrIncomplete
		}
		v.Returns[i].ProviderReceipt = id
		count++
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if count != len(expected) || total > amount || refund != nil && (*refund != amount || total != amount) {
		return ErrIncomplete
	}
	return nil
}

func retainedPointsProof(ctx context.Context, q retainedQuerier, tenant, country, customer, id string, points int64, reference string, v *retainedProof) error {
	if points == 0 {
		for _, r := range v.Returns {
			if r.Allocation.WalletPoints != 0 {
				return ErrIncomplete
			}
		}
		return nil
	}
	rows, err := q.Query(ctx, `SELECT id::text,tenant_id::text,country,customer_identity_id::text,entry_type,category,source_reference,COALESCE(reverses_entry_id::text,''),delta_points,idempotency_key FROM wallet.retained_point_receipts WHERE id=$1 OR reverses_entry_id=$1 ORDER BY id`, id)
	if err != nil {
		return err
	}
	defer rows.Close()
	found := false
	count := 0
	expected := map[string]int{}
	for i, r := range v.Returns {
		if r.Allocation.WalletPoints > 0 {
			expected["return-recovery-"+r.ID+"-wallet"] = i
		}
	}
	for rows.Next() {
		var rid, t, c, b, typ, category, ref, reverses, key string
		var delta int64
		if err = rows.Scan(&rid, &t, &c, &b, &typ, &category, &ref, &reverses, &delta, &key); err != nil {
			return err
		}
		if t != tenant || c != country || b != customer {
			return ErrIncomplete
		}
		if rid == id {
			if found || typ != "DEBIT" || category != "CHECKOUT_REDEMPTION" || ref != reference || delta != -points || reverses != "" {
				return ErrIncomplete
			}
			found = true
			continue
		}
		i, ok := expected[key]
		if !ok || v.Returns[i].PointReceipt != "" || typ != "REVERSAL" || category != "ORDER_REFUND" || reverses != id || ref != v.Returns[i].ID || delta != v.Returns[i].Allocation.WalletPoints {
			return ErrIncomplete
		}
		v.Returns[i].PointReceipt = rid
		count++
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if !found || count != len(expected) {
		return ErrIncomplete
	}
	return nil
}

func retainedCashProof(ctx context.Context, q retainedQuerier, tenant, country, customer, id string, minor int64, reference string, v *retainedProof) error {
	if minor == 0 {
		for _, r := range v.Returns {
			if r.Allocation.CashMinor != 0 {
				return ErrIncomplete
			}
		}
		return nil
	}
	rows, err := q.Query(ctx, `SELECT id::text,tenant_id::text,country,customer_identity_id::text,currency,entry_type,delta_minor,source_kind,source_reference,COALESCE(debit_entry_id::text,''),command_count,COALESCE(command_key,'') FROM wallet.retained_cash_receipts WHERE id=$1 OR debit_entry_id=$1 ORDER BY id`, id)
	if err != nil {
		return err
	}
	found := false
	count := 0
	expected := map[string]int{}
	for i, r := range v.Returns {
		if r.Allocation.CashMinor > 0 {
			expected["cash-return-"+r.ID] = i
		}
	}
	for rows.Next() {
		var rid, t, c, b, currency, typ, kind, ref, debit, key string
		var delta, commands int64
		if err = rows.Scan(&rid, &t, &c, &b, &currency, &typ, &delta, &kind, &ref, &debit, &commands, &key); err != nil {
			rows.Close()
			return err
		}
		if t != tenant || c != country || b != customer || currency != v.Currency || kind != SourceCatalog || ref != reference {
			rows.Close()
			return ErrIncomplete
		}
		if rid == id {
			if found || typ != "DEBIT" || delta != -minor || debit != "" {
				rows.Close()
				return ErrIncomplete
			}
			found = true
			continue
		}
		i, ok := expected[key]
		if !ok || v.Returns[i].CashReceipt != "" || commands != 1 || typ != "REFUND" || debit != id || delta != v.Returns[i].Allocation.CashMinor {
			rows.Close()
			return ErrIncomplete
		}
		v.Returns[i].CashReceipt = rid
		count++
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	if !found || count != len(expected) {
		return ErrIncomplete
	}
	var valid bool
	err = q.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM wallet.cash_finance_accounts a WHERE a.tenant_id=$1 AND a.country=$2 AND a.customer_identity_id=$3 AND a.currency=$4
 AND a.balance_minor>=0 AND a.balance_minor=a.ledger_minor AND a.funding_ledger_minor=a.funded_minor
 AND NOT EXISTS(SELECT 1 FROM wallet.cash_funding_requirements t
 LEFT JOIN payment.cash_wallet_funding_facts p ON p.id=t.payment_id AND p.tenant_id=t.tenant_id AND p.country=t.country AND p.customer_identity_id=t.customer_identity_id
 LEFT JOIN payment.hosted_initialization_authority h ON h.payment_id=t.payment_id AND h.tenant_id=t.tenant_id AND h.country=t.country AND h.customer_identity_id=t.customer_identity_id
 WHERE t.tenant_id=a.tenant_id AND t.country=a.country AND t.customer_identity_id=a.customer_identity_id AND t.currency=a.currency
 AND (p.id IS NULL OR h.payment_id IS NULL OR h.expires_at<>t.expires_at OR p.order_reference<>'cash-topup-'||t.topup_id::text OR p.amount_minor<>t.amount_minor OR p.currency<>t.currency OR p.method<>t.payment_method OR p.refunded_minor<>t.refunded_minor OR p.pending_refund_minor>0 OR p.status NOT IN ('CAPTURED','RECONCILED','REFUNDED') OR t.state='REQUIRES_REVIEW')))`, tenant, country, customer, v.Currency).Scan(&valid)
	if err != nil {
		return err
	}
	if !valid {
		return ErrIncomplete
	}
	return nil
}
