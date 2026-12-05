package fulfillment

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/bankverification"
	"github.com/yazhsab/planext4u-backend/internal/financial"
	"github.com/yazhsab/planext4u-backend/internal/settlementsource"
	"io"
	"sort"
	"strings"
)

func decodePayout(raw []byte, out any) bool {
	if len(raw) > 65536 {
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	return decoder.Decode(out) == nil && decoder.Decode(new(any)) == io.EOF
}

// A source change does not erase historical cash or free an uncertain transfer.
// It blocks new spending until the scoped reconciliation has been resolved.
func (s *PostgresService) checkPayoutAccount(ctx context.Context, tx pgx.Tx, p Payout, role, except string) error {
	var legacy bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM fulfillment.payouts h WHERE h.tenant_id=$1 AND h.country=$2 AND h.account_identity_id=$3 AND h.currency=$4 AND h.id::text<>$5 AND h.status<>'CANCELLED' AND NOT EXISTS(SELECT 1 FROM fulfillment.settlement_payout_transfers t WHERE t.payout_id=h.id))`, p.tenantID, p.country, p.AccountID, p.Amount.Currency, except).Scan(&legacy); err != nil {
		return err
	}
	if legacy {
		return ErrPayoutAuthority
	}
	rows, err := tx.Query(ctx, `SELECT payout_id::text,requires_reconciliation FROM fulfillment.settlement_payout_transfers WHERE tenant_id=$1 AND country=$2 AND account_identity_id=$3 AND currency=$4 AND payout_id::text<>$5 AND(verified_paid_minor>0 OR status NOT IN('FAILED','CANCELLED'))`, p.tenantID, p.country, p.AccountID, p.Amount.Currency, except)
	if err != nil {
		return err
	}
	ids := []string{}
	for rows.Next() {
		var id string
		var review bool
		if err = rows.Scan(&id, &review); err != nil {
			rows.Close()
			return err
		}
		if review {
			rows.Close()
			return ErrPayoutAuthority
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, id := range ids {
		job, e := readPayoutJob(ctx, tx, p.tenantID, p.country, id, false)
		if e != nil {
			return e
		}
		funding, e := s.validatePayoutFunding(ctx, tx, job.Payout, job.destination.ApplicationRole)
		if e != nil {
			return e
		}
		if funding.Fingerprint != job.fundingFingerprint {
			return ErrPayoutAuthority
		}
	}
	return nil
}

const (
	PayoutReserved    = "RESERVED"
	PayoutQueued      = "QUEUED"
	PayoutDispatching = "DISPATCHING"
	PayoutUnknown     = "UNKNOWN"
	PayoutPending     = "PENDING"
	PayoutPaid        = "PAID"
	PayoutFailed      = "FAILED"
	PayoutCancelled   = "CANCELLED"
	PayoutReview      = "REQUIRES_REVIEW"
)

func payoutLock(ctx context.Context, tx pgx.Tx, tenant, country, account string) error {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended($1,0))`, "commercialgeo:"+tenant); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "settlement:"+tenant+":"+country+":"+account); err != nil {
		return err
	}
	return nil
}
func (s *PostgresService) readPayoutDestination(ctx context.Context, q fulfillmentQuerier, tenant, country, account, role string) (PayoutDestination, error) {
	d := PayoutDestination{TenantID: tenant, Country: country, AccountID: account, ApplicationRole: role}
	var approvedName string
	err := q.QueryRow(ctx, `SELECT d.id::text,d.reference,d.provider_id,d.destination_reference,d.expected_name,CASE WHEN d.application_role='VENDOR' THEN v.bank_holder_name ELSE r.full_name END
 FROM bankverification.settlement_destinations d
 LEFT JOIN supply.settlement_vendor_payees v ON d.application_role='VENDOR' AND v.tenant_id=d.tenant_id AND v.country=d.country AND v.vendor_identity_id=d.subject_id AND v.bank_reference=d.reference
 LEFT JOIN fulfillment.rider_profiles r ON d.application_role='RIDER' AND r.tenant_id=d.tenant_id AND r.country=d.country AND r.rider_identity_id=d.subject_id AND r.bank_reference=d.reference AND r.bank_status='VERIFIED' AND r.status='APPROVED'
 WHERE d.tenant_id=$1 AND d.country=$2 AND d.subject_id=$3 AND d.application_role=$4
 AND identity.participant_is_operational(d.tenant_id::text,d.country::text,d.subject_id::text)
 AND((d.application_role='VENDOR' AND v.vendor_identity_id IS NOT NULL) OR(d.application_role='RIDER' AND r.rider_identity_id IS NOT NULL)) ORDER BY d.updated_at DESC,d.id DESC LIMIT 1`, tenant, country, account, role).Scan(&d.VerificationID, &d.BankReference, &d.ProviderVerificationID, &d.DestinationReference, &d.ExpectedHolderName, &approvedName)
	if errors.Is(err, pgx.ErrNoRows) {
		return d, ErrPayoutAuthority
	}
	if err != nil {
		return d, err
	}
	if !validPayoutDestination(d) || bankverification.NormalizeName(approvedName) != bankverification.NormalizeName(d.ExpectedHolderName) {
		return d, ErrPayoutAuthority
	}
	return d, nil
}
func payoutRole(actor Actor, requested string) (string, error) {
	rider, vendor := hasRole(actor, "RIDER"), hasAnyRole(actor, "VENDOR", "RESTAURANT_VENDOR")
	if requested == "" {
		if rider == vendor {
			return "", ErrInvalidRequest
		}
		if rider {
			return "RIDER", nil
		}
		return "VENDOR", nil
	}
	if requested == "RIDER" && rider || requested == "VENDOR" && vendor {
		return requested, nil
	}
	return "", ErrForbidden
}
func payoutEntries(ctx context.Context, tx pgx.Tx, tenant, country, account string, ids []string) ([]settlementsource.Entry, error) {
	entries := []settlementsource.Entry{}
	rows, err := tx.Query(ctx, `SELECT id::text,reference_id::text,kind,gross_minor,commission_minor,tax_minor,net_minor,currency,calculation_version,source_kind,source_snapshot,source_fingerprint FROM fulfillment.ledger_entries WHERE tenant_id=$1 AND country=$2 AND account_identity_id=$3 AND id=ANY($4::uuid[]) ORDER BY id`, tenant, country, account, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var e settlementsource.Entry
		if err = rows.Scan(&e.ID, &e.ReferenceID, &e.Kind, &e.GrossMinor, &e.CommissionMinor, &e.TaxMinor, &e.NetMinor, &e.Currency, &e.CalculationVersion, &e.SourceKind, &e.SourceSnapshot, &e.SourceFingerprint); err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if len(entries) != len(ids) {
		return nil, ErrNotFound
	}
	return entries, nil
}
func (s *PostgresService) validatePayoutFunding(ctx context.Context, tx pgx.Tx, p Payout, role string) (settlementsource.Snapshot, error) {
	_, _, validator := s.payoutConfiguration.current()
	if validator == nil {
		return settlementsource.Snapshot{}, ErrPayoutAuthority
	}
	entries, err := payoutEntries(ctx, tx, p.tenantID, p.country, p.AccountID, p.EntryIDs)
	if err != nil {
		return settlementsource.Snapshot{}, err
	}
	snapshot, err := validator(ctx, tx, settlementsource.Scope{TenantID: p.tenantID, Country: p.country, AccountID: p.AccountID, ApplicationRole: role}, entries)
	if err != nil {
		return snapshot, err
	}
	if snapshot.AmountMinor != p.Amount.AmountMinor || snapshot.Currency != p.Amount.Currency || snapshot.AmountMinor <= 0 || snapshot.AmountMinor > financial.MaxSafeMinor || len(snapshot.Fingerprint) != 64 {
		return snapshot, ErrPayoutAuthority
	}
	return snapshot, nil
}

func (s *PostgresService) RequestPayoutForRole(actor Actor, key, role string, ids []string) (Payout, bool, error) {
	if !postgresFulfillmentActor(actor) || !validKey(key) || len(ids) < 1 || len(ids) > 500 || !allFulfillmentUUIDs(ids) {
		return Payout{}, false, ErrInvalidRequest
	}
	_, provider, validator := s.payoutConfiguration.current()
	if provider == nil || validator == nil {
		return Payout{}, false, ErrPayoutUnavailable
	}
	role, err := payoutRole(actor, role)
	if err != nil {
		return Payout{}, false, err
	}
	canonical := append([]string{}, ids...)
	sort.Strings(canonical)
	for i := 1; i < len(canonical); i++ {
		if canonical[i] == canonical[i-1] {
			return Payout{}, false, ErrInvalidRequest
		}
	}
	fingerprint := digest(struct {
		Role    string
		Entries []string
	}{role, canonical})
	ctx, cancel := context.WithTimeout(context.Background(), fulfillmentOperationTimeout)
	defer cancel()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Payout{}, false, err
	}
	defer tx.Rollback(ctx)
	if err = payoutLock(ctx, tx, actor.TenantID, actor.Country, actor.Subject); err != nil {
		return Payout{}, false, err
	}
	var replay Payout
	if found, e := loadFulfillmentReplay(ctx, tx, actor, "payout-request", key, fingerprint, &replay); e != nil {
		return Payout{}, false, e
	} else if found {
		job, e := readPayoutJob(ctx, tx, actor.TenantID, actor.Country, replay.ID, false)
		return job.Payout, true, e
	}
	d, err := s.readPayoutDestination(ctx, tx, actor.TenantID, actor.Country, actor.Subject, role)
	if err != nil {
		return Payout{}, false, err
	}
	entries, err := payoutEntries(ctx, tx, actor.TenantID, actor.Country, actor.Subject, canonical)
	if err != nil {
		return Payout{}, false, err
	}
	var amount int64
	currency := ""
	for _, e := range entries {
		if e.NetMinor <= 0 || currency != "" && currency != e.Currency {
			return Payout{}, false, ErrConflict
		}
		var ok bool
		amount, ok = settlementAdd(amount, e.NetMinor)
		if !ok || amount > financial.MaxSafeMinor {
			return Payout{}, false, ErrInvalidRequest
		}
		currency = e.Currency
	}
	now := s.Now()
	var cooled bool
	if err = tx.QueryRow(ctx, `SELECT bool_and(available_at<=$4) FROM fulfillment.ledger_entries WHERE tenant_id=$1 AND country=$2 AND account_identity_id=$3 AND id=ANY($5::uuid[])`, actor.TenantID, actor.Country, actor.Subject, now, canonical).Scan(&cooled); err != nil {
		return Payout{}, false, err
	}
	if !cooled {
		return Payout{}, false, ErrForbidden
	}
	p := Payout{ID: uuid.NewString(), AccountID: actor.Subject, ApplicationRole: role, BankReference: d.BankReference, Revision: 1, Amount: Money{AmountMinor: amount, Currency: currency}, EntryIDs: canonical, Status: "PENDING_REVIEW", CanCancel: true, CreatedAt: now, UpdatedAt: now, tenantID: actor.TenantID, country: actor.Country}
	if !validPayoutTransfer(PayoutTransfer{PayoutDestination: d, PayoutID: p.ID, AmountMinor: amount, Currency: currency}) {
		return Payout{}, false, ErrInvalidRequest
	}
	funding, err := s.validatePayoutFunding(ctx, tx, p, role)
	if err != nil {
		return Payout{}, false, err
	}
	if err = s.checkPayoutAccount(ctx, tx, p, role, ""); err != nil {
		return Payout{}, false, err
	}
	_, err = tx.Exec(ctx, `INSERT INTO fulfillment.payouts(id,tenant_id,country,account_identity_id,revision,amount_minor,currency,status,entry_ids,attempt_count,created_at,updated_at) VALUES($1,$2,$3,$4,1,$5,$6,'PENDING_REVIEW',$7,0,$8,$8)`, p.ID, actor.TenantID, actor.Country, actor.Subject, amount, currency, canonical, now)
	if err != nil {
		return Payout{}, false, err
	}
	for _, entry := range canonical {
		if _, err = tx.Exec(ctx, `INSERT INTO fulfillment.payout_entry_claims(ledger_entry_id,payout_id) VALUES($1,$2)`, entry, p.ID); err != nil {
			return Payout{}, false, ErrConflict
		}
	}
	_, err = tx.Exec(ctx, `INSERT INTO fulfillment.settlement_payout_transfers(payout_id,tenant_id,country,account_identity_id,application_role,amount_minor,currency,bank_reference,verification_id,provider_verification_id,destination_reference,expected_holder_name,funding_fingerprint,status,next_attempt_at,created_at,updated_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,'RESERVED',$14,$14,$14)`, p.ID, actor.TenantID, actor.Country, actor.Subject, role, amount, currency, d.BankReference, d.VerificationID, d.ProviderVerificationID, d.DestinationReference, d.ExpectedHolderName, funding.Fingerprint, now)
	if err != nil {
		return Payout{}, false, err
	}
	if err = storeFulfillmentReplay(ctx, tx, actor, "payout-request", key, fingerprint, p, now); err != nil {
		return Payout{}, false, err
	}
	return p, false, tx.Commit(ctx)
}

func (s *PostgresService) ApplyPayout(ctx context.Context, a PayoutAuthorization, action, target string, raw []byte) error {
	if !fulfillmentIsUUID(a.TenantID) || !fulfillmentIsUUID(a.RequestedBy) || !fulfillmentIsUUID(a.ApprovedBy) || a.RequestedBy == a.ApprovedBy || len(a.Country) != 2 || !validKey(a.ChangeID) || len(strings.TrimSpace(a.Reason)) < 8 || len(a.Reason) > 500 {
		return ErrForbidden
	}
	var input PayoutRevisionInput
	if !decodePayout(raw, &input) || input.PayoutID != target || !fulfillmentIsUUID(target) || input.ExpectedRevision < 1 {
		return ErrInvalidRequest
	}
	_, provider, validator := s.payoutConfiguration.current()
	if action != "CANCEL_PAYOUT" && (provider == nil || validator == nil) {
		return ErrPayoutUnavailable
	}
	fingerprint := digest(struct {
		Authorization  PayoutAuthorization
		Action, Target string
		Input          PayoutRevisionInput
	}{a, action, target, input})
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var account string
	if err = tx.QueryRow(ctx, `SELECT account_identity_id::text FROM fulfillment.payouts WHERE tenant_id=$1 AND country=$2 AND id=$3`, a.TenantID, a.Country, target).Scan(&account); errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	if account == a.RequestedBy || account == a.ApprovedBy {
		return ErrForbidden
	}
	if err = payoutLock(ctx, tx, a.TenantID, a.Country, account); err != nil {
		return err
	}
	var previous, tenant, country string
	err = tx.QueryRow(ctx, `SELECT fingerprint,tenant_id::text,country FROM fulfillment.settlement_payout_commands WHERE change_id=$1`, a.ChangeID).Scan(&previous, &tenant, &country)
	if err == nil {
		if previous != fingerprint || tenant != a.TenantID || country != a.Country {
			return ErrIdempotencyConflict
		}
		return nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	j, err := readPayoutJob(ctx, tx, a.TenantID, a.Country, target, true)
	if err != nil {
		return err
	}
	if j.Revision != input.ExpectedRevision {
		return ErrConflict
	}
	now := s.Now()
	switch action {
	case "APPROVE_PAYOUT":
		if j.transferStatus != PayoutReserved || j.dispatchStarted != nil {
			return ErrInvalidTransition
		}
		destination, e := s.readPayoutDestination(ctx, tx, a.TenantID, a.Country, account, j.destination.ApplicationRole)
		if e != nil {
			return e
		}
		if destination != j.destination {
			return ErrPayoutAuthority
		}
		funding, e := s.validatePayoutFunding(ctx, tx, j.Payout, j.destination.ApplicationRole)
		if e != nil {
			return e
		}
		if funding.Fingerprint != j.fundingFingerprint {
			return ErrPayoutAuthority
		}
		if err = s.checkPayoutAccount(ctx, tx, j.Payout, j.destination.ApplicationRole, j.ID); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE fulfillment.settlement_payout_transfers SET status='QUEUED',next_attempt_at=$2,updated_at=$2 WHERE payout_id=$1`, target, now)
		if err == nil {
			_, err = tx.Exec(ctx, `UPDATE fulfillment.payouts SET status='QUEUED',first_approver_identity_id=$2,second_approver_identity_id=$3,revision=revision+1,updated_at=$4 WHERE id=$1`, target, a.RequestedBy, a.ApprovedBy, now)
		}
	case "CANCEL_PAYOUT":
		if j.dispatchStarted != nil || j.verifiedPaid != 0 || j.transferStatus == PayoutCancelled || j.transferStatus == PayoutFailed {
			return ErrInvalidTransition
		}
		_, err = tx.Exec(ctx, `UPDATE fulfillment.settlement_payout_transfers SET status='CANCELLED',lease_token=NULL,lease_until=NULL,updated_at=$2 WHERE payout_id=$1`, target, now)
		if err == nil {
			_, err = tx.Exec(ctx, `UPDATE fulfillment.payouts SET status='CANCELLED',revision=revision+1,updated_at=$2 WHERE id=$1`, target, now)
		}
		if err == nil {
			_, err = tx.Exec(ctx, `DELETE FROM fulfillment.payout_entry_claims WHERE payout_id=$1`, target)
		}
	case "RETRY_PAYOUT":
		if j.transferStatus == PayoutCancelled || j.transferStatus == PayoutReserved {
			return ErrInvalidTransition
		}
		if j.dispatchStarted == nil {
			destination, e := s.readPayoutDestination(ctx, tx, a.TenantID, a.Country, account, j.destination.ApplicationRole)
			if e != nil {
				return e
			}
			if destination != j.destination {
				return ErrPayoutAuthority
			}
			funding, e := s.validatePayoutFunding(ctx, tx, j.Payout, j.destination.ApplicationRole)
			if e != nil {
				return e
			}
			if funding.Fingerprint != j.fundingFingerprint {
				return ErrPayoutAuthority
			}
		}
		next := PayoutUnknown
		if j.dispatchStarted == nil {
			next = PayoutQueued
		}
		_, err = tx.Exec(ctx, `UPDATE fulfillment.settlement_payout_transfers SET status=$2,requires_reconciliation=CASE WHEN dispatch_started_at IS NULL THEN false ELSE requires_reconciliation END,lease_token=NULL,lease_until=NULL,next_attempt_at=$3,updated_at=$3 WHERE payout_id=$1`, target, next, now)
		if err == nil {
			_, err = tx.Exec(ctx, `UPDATE fulfillment.payouts SET status=$2,revision=revision+1,updated_at=$3 WHERE id=$1`, target, next, now)
		}
	default:
		return ErrInvalidRequest
	}
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO fulfillment.settlement_payout_commands(change_id,tenant_id,country,requested_by,approved_by,action,target_id,fingerprint,reason,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, a.ChangeID, a.TenantID, a.Country, a.RequestedBy, a.ApprovedBy, action, target, fingerprint, a.Reason, now)
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}
