package franchisepayout

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/financial"
	"github.com/yazhsab/planext4u-backend/internal/franchise"
)

type Service struct {
	pool     *pgxpool.Pool
	provider Provider
	clock    func() time.Time
}

func NewService(pool *pgxpool.Pool, provider Provider, clock func() time.Time) (*Service, error) {
	if pool == nil || clock == nil {
		return nil, ErrInvalid
	}
	return &Service{pool: pool, provider: provider, clock: clock}, nil
}

func (s *Service) ProviderConfigured() bool { return s.provider != nil }

func (s *Service) Ready(ctx context.Context) error {
	var ready bool
	err := s.pool.QueryRow(ctx, `SELECT to_regclass('fulfillment.franchise_payouts') IS NOT NULL
 AND to_regclass('fulfillment.franchise_payout_receipts') IS NOT NULL
 AND to_regclass('fulfillment.franchise_payout_commands') IS NOT NULL
 AND to_regclass('bankverification.franchise_destinations') IS NOT NULL`).Scan(&ready)
	if err != nil {
		return err
	}
	if !ready {
		return ErrUnavailable
	}
	return nil
}

func validID(value string) bool {
	v, err := uuid.Parse(value)
	return err == nil && v != uuid.Nil && v.String() == value
}
func validScope(tenant, country string) bool {
	return validID(tenant) && regexp.MustCompile(`^[A-Z]{2}$`).MatchString(country)
}
func opaque(value string) bool {
	return regexp.MustCompile(`^[A-Za-z0-9._:-]{1,160}$`).MatchString(value)
}
func bankReference(value string) bool {
	return regexp.MustCompile(`^bankref_[a-f0-9]{32}$`).MatchString(value)
}
func decode(raw []byte, out any) bool {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	return len(raw) <= 65536 && d.Decode(out) == nil && d.Decode(new(any)) == io.EOF
}
func digest(value any) string {
	raw, _ := json.Marshal(value)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
func lock(ctx context.Context, tx pgx.Tx, tenant, country string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "franchise:"+tenant+":"+country)
	return err
}

// Apply is called by the governed executor after independent fresh-MFA approval.
// No external provider call is made before the complete payout intent commits.
func (s *Service) Apply(ctx context.Context, a franchise.Authorization, action, target string, raw []byte) error {
	if !validScope(a.TenantID, a.Country) || !validID(a.RequestedBy) || !validID(a.ApprovedBy) || a.RequestedBy == a.ApprovedBy || !opaque(a.ChangeID) || len(a.ChangeID) < 8 || len(strings.TrimSpace(a.Reason)) < 8 || len(a.Reason) > 500 {
		return ErrForbidden
	}
	if !validID(target) || len(raw) > 65536 {
		return ErrInvalid
	}
	fingerprint := digest(struct {
		Action, Target              string
		Payload                     json.RawMessage
		Requester, Approver, Reason string
	}{action, target, raw, a.RequestedBy, a.ApprovedBy, a.Reason})
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = lock(ctx, tx, a.TenantID, a.Country); err != nil {
		return err
	}
	var prior, tenant, country string
	err = tx.QueryRow(ctx, `SELECT fingerprint,tenant_id::text,country FROM fulfillment.franchise_payout_commands WHERE change_id=$1`, a.ChangeID).Scan(&prior, &tenant, &country)
	if err == nil {
		if prior != fingerprint || tenant != a.TenantID || country != a.Country {
			return ErrConflict
		}
		return nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	now := s.clock().UTC()
	switch action {
	case RequestPayout:
		if s.provider == nil {
			return ErrUnavailable
		}
		var input Request
		if !decode(raw, &input) || !validID(input.HolderID) || !bankReference(input.BankReference) || input.AmountMinor <= 0 || input.AmountMinor > financial.MaxSafeMinor || !regexp.MustCompile(`^[A-Z]{3}$`).MatchString(input.Currency) {
			return ErrInvalid
		}
		destination, e := readDestination(ctx, tx, a.TenantID, a.Country, input.HolderID, input.BankReference, now)
		if e != nil {
			return e
		}
		account, e := accountFor(ctx, tx, a.TenantID, a.Country, input.HolderID, input.Currency, now, nil)
		if e != nil {
			return e
		}
		if account.AvailableMinor < input.AmountMinor {
			return ErrInsufficient
		}
		inserted, e := tx.Exec(ctx, `INSERT INTO fulfillment.franchise_payouts(id,tenant_id,country,holder_id,bank_reference,verification_id,provider_verification_id,destination_reference,expected_holder_name,amount_minor,currency,status,next_attempt_at,created_at,updated_at)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,'QUEUED',$12,$12,$12) ON CONFLICT(id) DO NOTHING`, target, a.TenantID, a.Country, input.HolderID, input.BankReference, destination.VerificationID, destination.ProviderVerificationID, destination.DestinationReference, destination.ExpectedHolderName, input.AmountMinor, input.Currency, now)
		err = e
		if err == nil && inserted.RowsAffected() != 1 {
			return ErrConflict
		}
	case CancelPayout, RetryPayout:
		var input RevisionCommand
		if !decode(raw, &input) || input.PayoutID != target || input.ExpectedRevision < 1 {
			return ErrInvalid
		}
		job, e := readJob(ctx, tx, a.TenantID, a.Country, target)
		if e != nil {
			return e
		}
		if job.Revision != input.ExpectedRevision {
			return ErrConflict
		}
		if action == CancelPayout {
			if job.dispatchStarted != nil || job.Status != Queued && job.Status != Review {
				return ErrConflict
			}
			_, err = tx.Exec(ctx, `UPDATE fulfillment.franchise_payouts SET status='CANCELLED',revision=revision+1,lease_token=NULL,lease_until=NULL,updated_at=$4 WHERE tenant_id=$1 AND country=$2 AND id=$3`, a.TenantID, a.Country, target, now)
		} else {
			if s.provider == nil {
				return ErrUnavailable
			}
			if job.Status != Review && !job.RequiresReconciliation && !(job.dispatchStarted != nil && (job.Status == Paid || job.Status == Failed)) {
				return ErrConflict
			}
			if job.dispatchStarted != nil {
				// A recheck is permission to seek evidence. Keep a known-cash
				// reconciliation hold until that evidence confirms settlement.
				_, err = tx.Exec(ctx, `UPDATE fulfillment.franchise_payouts SET status='UNKNOWN',requires_reconciliation=requires_reconciliation AND verified_paid_minor>0,revision=revision+1,lease_token=NULL,lease_until=NULL,next_attempt_at=$4,updated_at=$4 WHERE tenant_id=$1 AND country=$2 AND id=$3`, a.TenantID, a.Country, target, now)
				break
			}
			if _, e = readDestination(ctx, tx, a.TenantID, a.Country, job.HolderID, job.BankReference, now); e != nil {
				return e
			}
			account, e := accountFor(ctx, tx, a.TenantID, a.Country, job.HolderID, job.Currency, now, nil)
			if e != nil {
				return e
			}
			if account.RequiresReconciliation {
				return ErrInsufficient
			}
			_, err = tx.Exec(ctx, `UPDATE fulfillment.franchise_payouts SET status='QUEUED',revision=revision+1,lease_token=NULL,lease_until=NULL,next_attempt_at=$4,updated_at=$4 WHERE tenant_id=$1 AND country=$2 AND id=$3`, a.TenantID, a.Country, target, now)
		}
	default:
		return ErrInvalid
	}
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO fulfillment.franchise_payout_commands(change_id,tenant_id,country,requested_by,approved_by,action,target_id,fingerprint,reason,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, a.ChangeID, a.TenantID, a.Country, a.RequestedBy, a.ApprovedBy, action, target, fingerprint, a.Reason, now)
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func readDestination(ctx context.Context, tx pgx.Tx, tenant, country, holder, reference string, now time.Time) (Destination, error) {
	d := Destination{TenantID: tenant, Country: country, HolderID: holder, BankReference: reference}
	err := tx.QueryRow(ctx, `SELECT d.id::text,d.provider_id,d.destination_reference,d.expected_name
 FROM bankverification.franchise_destinations d
 WHERE d.tenant_id=$1 AND d.country=$2 AND d.subject_id=$3 AND d.reference=$4
 AND EXISTS(SELECT 1 FROM identity.franchise_license_holders i WHERE i.id=d.subject_id::text AND i.tenant_id=d.tenant_id::text)
 AND identity.participant_is_operational(d.tenant_id::text,d.country::text,d.subject_id::text)
 AND EXISTS(SELECT 1 FROM fulfillment.franchise_licenses l WHERE l.tenant_id=d.tenant_id AND l.country=d.country AND l.holder_id=d.subject_id AND l.valid_from<=$5 AND (l.valid_until IS NULL OR l.valid_until>$5))`, tenant, country, holder, reference, now).Scan(&d.VerificationID, &d.ProviderVerificationID, &d.DestinationReference, &d.ExpectedHolderName)
	if errors.Is(err, pgx.ErrNoRows) {
		return d, ErrUnverified
	}
	if err != nil {
		return d, err
	}
	if !validID(d.VerificationID) || !opaque(d.ProviderVerificationID) || !opaque(d.DestinationReference) || len(d.ExpectedHolderName) < 2 {
		return d, ErrUnverified
	}
	return d, nil
}
