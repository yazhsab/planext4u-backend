package fulfillment

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/financial"
	"github.com/yazhsab/planext4u-backend/internal/settlementsource"
)

func canReadPayoutAccount(actor Actor, account string) bool {
	return postgresFulfillmentActor(actor) && fulfillmentIsUUID(account) && (hasAnyRole(actor, "FINANCE", "OPS_ADMIN", "SUPER_ADMIN") || actor.Subject == account && hasAnyRole(actor, "RIDER", "VENDOR", "RESTAURANT_VENDOR"))
}
func (s *PostgresService) LedgerForRole(actor Actor, account, role string) ([]LedgerEntry, error) {
	if configured, _, _ := s.payoutConfiguration.current(); !configured {
		return s.Ledger(actor, account)
	}
	if !canReadPayoutAccount(actor, account) {
		return nil, ErrForbidden
	}
	if !hasAnyRole(actor, "FINANCE", "OPS_ADMIN", "SUPER_ADMIN") {
		var err error
		role, err = payoutRole(actor, role)
		if err != nil {
			return nil, err
		}
	} else if role == "" {
		role = "RIDER"
	}
	if role != "RIDER" && role != "VENDOR" {
		return nil, ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(context.Background(), fulfillmentOperationTimeout)
	defer cancel()
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	rows, err := tx.Query(ctx, ledgerSelect+` WHERE tenant_id=$1 AND country=$2 AND account_identity_id=$3 ORDER BY created_at DESC,id DESC LIMIT 1000`, actor.TenantID, actor.Country, account)
	if err != nil {
		return nil, err
	}
	values := []LedgerEntry{}
	ids := []string{}
	for rows.Next() {
		entry, e := scanPostgresLedgerEntry(rows)
		if e != nil {
			rows.Close()
			return nil, e
		}
		values = append(values, entry)
		ids = append(ids, entry.ID)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return values, tx.Commit(ctx)
	}
	_, provider, validator := s.payoutConfiguration.current()
	bankReady := true
	if _, e := s.readPayoutDestination(ctx, tx, actor.TenantID, actor.Country, account, role); e != nil {
		if !errors.Is(e, ErrPayoutAuthority) {
			return nil, e
		}
		bankReady = false
	}
	claimed := map[string]string{}
	claimRows, err := tx.Query(ctx, `SELECT c.ledger_entry_id::text,p.status FROM fulfillment.payout_entry_claims c JOIN fulfillment.payouts p ON p.id=c.payout_id WHERE p.tenant_id=$1 AND p.country=$2 AND p.account_identity_id=$3 AND c.ledger_entry_id=ANY($4::uuid[])`, actor.TenantID, actor.Country, account, ids)
	if err != nil {
		return nil, err
	}
	for claimRows.Next() {
		var id, state string
		if err = claimRows.Scan(&id, &state); err != nil {
			claimRows.Close()
			return nil, err
		}
		claimed[id] = state
	}
	err = claimRows.Err()
	claimRows.Close()
	if err != nil {
		return nil, err
	}
	entries, err := payoutEntries(ctx, tx, actor.TenantID, actor.Country, account, ids)
	if err != nil {
		return nil, err
	}
	byID := map[string]settlementsource.Entry{}
	for _, e := range entries {
		byID[e.ID] = e
	}
	candidates := []settlementsource.Entry{}
	if provider != nil && validator != nil && bankReady {
		for _, entry := range values {
			e := byID[entry.ID]
			_, reserved := claimed[entry.ID]
			matching := role == "RIDER" && e.SourceKind == settlementsource.SourceRiderTask || role == "VENDOR" && (e.SourceKind == settlementsource.SourceCatalog || e.SourceKind == settlementsource.SourceBooking || e.SourceKind == settlementsource.SourceFood)
			if matching && !reserved && !entry.AvailableAt.After(s.Now()) {
				candidates = append(candidates, e)
			}
		}
	}
	eligible := map[string]bool{}
	if len(candidates) > 0 {
		eligible, err = validateEligibleEntries(ctx, tx, validator, settlementsource.Scope{TenantID: actor.TenantID, Country: actor.Country, AccountID: account, ApplicationRole: role}, candidates)
		if err != nil {
			return nil, err
		}
	}
	accountReview := false
	if len(values) > 0 && validator != nil {
		e := s.checkPayoutAccount(ctx, tx, Payout{AccountID: account, Amount: Money{Currency: values[0].Net.Currency}, tenantID: actor.TenantID, country: actor.Country}, role, "")
		if errors.Is(e, ErrPayoutAuthority) || errors.Is(e, settlementsource.ErrIneligible) {
			accountReview = true
		} else if e != nil {
			return nil, e
		}
	}
	for i := range values {
		entry := &values[i]
		entry.PayoutState = "REQUIRES_REVIEW"
		if state, exists := claimed[entry.ID]; exists {
			entry.PayoutState = "RESERVED"
			if state == PayoutPaid {
				entry.PayoutState = "PAID"
			}
			continue
		}
		if entry.AvailableAt.After(s.Now()) {
			entry.PayoutState = "COOLING"
			continue
		}
		if provider == nil || validator == nil {
			entry.PayoutState = "UNAVAILABLE"
			continue
		}
		if !bankReady {
			entry.PayoutState = "ACCOUNT_NOT_VERIFIED"
			continue
		}
		if !accountReview && eligible[entry.ID] && entry.Net.AmountMinor > 0 && entry.Net.AmountMinor <= financial.MaxSafeMinor {
			entry.PayoutEligible = true
			entry.PayoutState = "AVAILABLE"
		}
	}
	return values, tx.Commit(ctx)
}
func (s *PostgresService) authorityPayouts(actor Actor, account string) ([]Payout, error) {
	if !canReadPayoutAccount(actor, account) {
		return nil, ErrForbidden
	}
	ctx, cancel := context.WithTimeout(context.Background(), fulfillmentOperationTimeout)
	defer cancel()
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	rows, err := tx.Query(ctx, payoutSelect+` WHERE tenant_id=$1 AND country=$2 AND account_identity_id=$3 ORDER BY created_at DESC,id DESC LIMIT 1000`, actor.TenantID, actor.Country, account)
	if err != nil {
		return nil, err
	}
	values := []Payout{}
	for rows.Next() {
		p, e := scanPostgresPayout(rows)
		if e != nil {
			rows.Close()
			return nil, e
		}
		values = append(values, p)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	for i, p := range values {
		j, e := readPayoutJob(ctx, tx, actor.TenantID, actor.Country, p.ID, false)
		if errors.Is(e, ErrPayoutAuthority) {
			values[i].Status = PayoutReview
			values[i].RequiresReconciliation = true
			continue
		}
		if e != nil {
			return nil, e
		}
		values[i] = j.Payout
	}
	return values, tx.Commit(ctx)
}
func (s *PostgresService) authorityReconciliation(actor Actor, account string) (Reconciliation, error) {
	result := Reconciliation{AccountID: account, CalculationVersion: "provider-verified-settlement-v1"}
	if !canReadPayoutAccount(actor, account) || !hasAnyRole(actor, "FINANCE", "OPS_ADMIN", "SUPER_ADMIN") || !actor.MFAVerified {
		return result, ErrForbidden
	}
	ctx, cancel := context.WithTimeout(context.Background(), fulfillmentOperationTimeout)
	defer cancel()
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return result, err
	}
	defer tx.Rollback(ctx)
	if err = tx.QueryRow(ctx, `SELECT COALESCE(sum(net_minor),0),COALESCE(max(currency),'') FROM fulfillment.ledger_entries WHERE tenant_id=$1 AND country=$2 AND account_identity_id=$3`, actor.TenantID, actor.Country, account).Scan(&result.LedgerNetMinor, &result.Currency); err != nil {
		return result, err
	}
	if err = tx.QueryRow(ctx, `SELECT COALESCE(sum(t.verified_paid_minor),0),COALESCE(sum(p.amount_minor) FILTER(WHERE t.verified_paid_minor=0 AND t.status NOT IN('FAILED','CANCELLED')),0),COALESCE(bool_or(t.requires_reconciliation),false) FROM fulfillment.payouts p JOIN fulfillment.settlement_payout_transfers t ON t.payout_id=p.id WHERE p.tenant_id=$1 AND p.country=$2 AND p.account_identity_id=$3`, actor.TenantID, actor.Country, account).Scan(&result.PaidMinor, &result.PendingMinor, &result.RequiresReconciliation); err != nil {
		return result, err
	}
	result.VerifiedPaidMinor = result.PaidMinor
	_, _, validator := s.payoutConfiguration.current()
	if validator == nil {
		return result, ErrPayoutAuthority
	}
	ledgerRows, e := tx.Query(ctx, `SELECT id::text FROM fulfillment.ledger_entries WHERE tenant_id=$1 AND country=$2 AND account_identity_id=$3 ORDER BY id LIMIT 10001`, actor.TenantID, actor.Country, account)
	if e != nil {
		return result, e
	}
	ids := []string{}
	for ledgerRows.Next() {
		var id string
		if e = ledgerRows.Scan(&id); e != nil {
			ledgerRows.Close()
			return result, e
		}
		ids = append(ids, id)
	}
	e = ledgerRows.Err()
	ledgerRows.Close()
	if e != nil {
		return result, e
	}
	if len(ids) > 10000 {
		return result, ErrPayoutUnavailable
	}
	entries, e := payoutEntries(ctx, tx, actor.TenantID, actor.Country, account, ids)
	if e != nil {
		return result, e
	}
	var eligibleMinor int64
	for _, role := range []string{"VENDOR", "RIDER"} {
		group := []settlementsource.Entry{}
		for _, entry := range entries {
			if role == "RIDER" && entry.SourceKind == settlementsource.SourceRiderTask || role == "VENDOR" && (entry.SourceKind == settlementsource.SourceCatalog || entry.SourceKind == settlementsource.SourceFood || entry.SourceKind == settlementsource.SourceBooking) {
				group = append(group, entry)
			}
		}
		eligible, e := validateEligibleEntries(ctx, tx, validator, settlementsource.Scope{TenantID: actor.TenantID, Country: actor.Country, AccountID: account, ApplicationRole: role}, group)
		if e != nil {
			return result, e
		}
		for _, entry := range group {
			if eligible[entry.ID] {
				var ok bool
				eligibleMinor, ok = settlementAdd(eligibleMinor, entry.NetMinor)
				if !ok {
					return result, ErrPayoutAuthority
				}
			}
		}
	}
	if err = tx.QueryRow(ctx, `SELECT COALESCE(sum(amount_minor),0) FROM fulfillment.payouts p WHERE tenant_id=$1 AND country=$2 AND account_identity_id=$3 AND status<>'CANCELLED' AND NOT EXISTS(SELECT 1 FROM fulfillment.settlement_payout_transfers t WHERE t.payout_id=p.id)`, actor.TenantID, actor.Country, account).Scan(&result.UnverifiedLegacyMinor); err != nil {
		return result, err
	}
	if result.UnverifiedLegacyMinor > 0 {
		result.RequiresReconciliation = true
	}
	// Known paid cash remains monotonic. A shortfall is a reconciliation fact,
	// never a claimed bank clawback or automatic debit of a recipient account.
	if result.PaidMinor > eligibleMinor {
		result.FundingShortfallMinor = result.PaidMinor - eligibleMinor
		result.RequiresReconciliation = true
	}
	result.VarianceMinor = result.LedgerNetMinor - result.PaidMinor - result.PendingMinor
	if result.VarianceMinor < 0 {
		result.RequiresReconciliation = true
	}
	return result, tx.Commit(ctx)
}
