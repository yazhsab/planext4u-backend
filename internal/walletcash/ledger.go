package walletcash

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/financial"
	"github.com/yazhsab/planext4u-backend/internal/payment"
)

type Service struct {
	pool     *pgxpool.Pool
	payments PaymentService
	clock    func() time.Time
	payer    func(context.Context, Scope) (payment.Payer, error)
}

func NewService(pool *pgxpool.Pool, payments PaymentService, clock func() time.Time) (*Service, error) {
	if pool == nil || payments == nil || clock == nil {
		return nil, ErrInvalid
	}
	return &Service{pool: pool, payments: payments, clock: clock}, nil
}
func (s *Service) SetPayerResolver(f func(context.Context, Scope) (payment.Payer, error)) {
	s.payer = f
}
func (s *Service) Ready(ctx context.Context) error {
	var ready bool
	if err := s.pool.QueryRow(ctx, `SELECT to_regclass('payment.hosted_initialization_authority') IS NOT NULL AND to_regclass('wallet.cash_accounts') IS NOT NULL AND to_regclass('wallet.cash_topup_intents') IS NOT NULL AND to_regclass('wallet.cash_funding_refund_authorizations') IS NOT NULL AND to_regclass('payment.cash_wallet_funding_facts') IS NOT NULL`).Scan(&ready); err != nil {
		return err
	}
	if !ready {
		return ErrReview
	}
	return nil
}
func validID(v string) bool {
	id, e := uuid.Parse(v)
	return e == nil && id != uuid.Nil && id.String() == v
}
func validScope(v Scope) bool {
	return validID(v.TenantID) && validID(v.CustomerID) && (v.Country == "IN" || v.Country == "NG")
}

var keyPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{8,128}$`)
var sourcePattern = regexp.MustCompile(`^[A-Z][A-Z_]{1,31}$`)

func validKey(v string) bool    { return keyPattern.MatchString(v) }
func validSource(v Source) bool { return sourcePattern.MatchString(v.Kind) && validKey(v.ID) }
func currency(v Scope) string {
	if v.Country == "IN" {
		return "INR"
	}
	return "NGN"
}
func provider(v Scope) payment.Method {
	if v.Country == "IN" {
		return payment.MethodRazorpay
	}
	return payment.MethodPaystack
}
func payScope(v Scope) payment.Scope {
	return payment.Scope{TenantID: v.TenantID, Country: v.Country, CustomerID: v.CustomerID}
}
func validMoney(scope Scope, v payment.Money) bool {
	return v.AmountMinor > 0 && v.AmountMinor <= financial.MaxSafeMinor && v.Currency == currency(scope)
}
func fingerprint(v any) string {
	raw, _ := json.Marshal(v)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// Every operation on one monetary account shares this lock, including funding
// recovery. Reservations deliberately have no clock-based expiry: the owning
// purchase must durably cancel its external effects before releasing funds.
func (s *Service) begin(ctx context.Context, scope Scope) (pgx.Tx, error) {
	if ctx == nil || !validScope(scope) {
		return nil, ErrInvalid
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "cash-wallet:"+scope.TenantID+":"+scope.Country+":"+scope.CustomerID); err == nil {
		_, err = tx.Exec(ctx, `INSERT INTO wallet.cash_accounts(tenant_id,country,customer_identity_id,currency,updated_at) VALUES($1,$2,$3,$4,$5) ON CONFLICT DO NOTHING`, scope.TenantID, scope.Country, scope.CustomerID, currency(scope), s.clock().UTC())
	}
	if err != nil {
		_ = tx.Rollback(ctx)
		return nil, err
	}
	return tx, nil
}

func account(ctx context.Context, tx pgx.Tx, scope Scope) (Account, error) {
	v := Account{Currency: currency(scope), Entries: []Entry{}}
	var ledger int64
	var fundingBalanced bool
	err := tx.QueryRow(ctx, `SELECT a.balance_minor,a.revision,
 COALESCE((SELECT sum(r.amount_minor) FROM wallet.cash_reservations r WHERE r.tenant_id=a.tenant_id AND r.country=a.country AND r.customer_identity_id=a.customer_identity_id AND r.currency=a.currency AND r.state='RESERVED'),0),
 COALESCE((SELECT sum(e.delta_minor) FROM wallet.cash_ledger_entries e WHERE e.tenant_id=a.tenant_id AND e.country=a.country AND e.customer_identity_id=a.customer_identity_id AND e.currency=a.currency),0),
 COALESCE((SELECT sum(e.delta_minor) FROM wallet.cash_ledger_entries e WHERE e.tenant_id=a.tenant_id AND e.country=a.country AND e.customer_identity_id=a.customer_identity_id AND e.currency=a.currency AND e.entry_type IN ('FUNDING','FUNDING_REVERSAL')),0)
 =COALESCE((SELECT sum(t.credited_minor-t.refunded_minor) FROM wallet.cash_topup_intents t WHERE t.tenant_id=a.tenant_id AND t.country=a.country AND t.customer_identity_id=a.customer_identity_id AND t.currency=a.currency AND t.credited_minor>0),0),
 EXISTS(SELECT 1 FROM wallet.cash_topup_intents t LEFT JOIN payment.cash_wallet_funding_facts p ON p.id=t.payment_id AND p.tenant_id=t.tenant_id AND p.country=t.country AND p.customer_identity_id=t.customer_identity_id
 WHERE t.tenant_id=a.tenant_id AND t.country=a.country AND t.customer_identity_id=a.customer_identity_id AND t.credited_minor>0 AND (
 p.id IS NULL OR NOT EXISTS(SELECT 1 FROM payment.hosted_initialization_authority h WHERE h.payment_id=t.payment_id AND h.tenant_id=t.tenant_id AND h.country=t.country AND h.customer_identity_id=t.customer_identity_id AND h.expires_at=t.expires_at) OR p.order_reference<>'cash-topup-'||t.id::text OR p.method<>t.payment_method OR p.amount_minor<>t.amount_minor OR p.currency<>t.currency
 OR p.refunded_minor<>t.refunded_minor OR p.pending_refund_minor>0
 OR p.status NOT IN ('CAPTURED','RECONCILED','REFUNDED') OR t.state='REQUIRES_REVIEW'))
 FROM wallet.cash_accounts a WHERE a.tenant_id=$1 AND a.country=$2 AND a.customer_identity_id=$3 AND a.currency=$4`, scope.TenantID, scope.Country, scope.CustomerID, currency(scope)).Scan(&v.BalanceMinor, &v.Revision, &v.ReservedMinor, &ledger, &fundingBalanced, &v.RequiresReconciliation)
	if err != nil {
		return v, err
	}
	if ledger != v.BalanceMinor || !fundingBalanced {
		v.RequiresReconciliation = true
	}
	v.AvailableMinor = max(int64(0), v.BalanceMinor-v.ReservedMinor)
	if v.BalanceMinor < 0 {
		v.DebtMinor = -v.BalanceMinor
		v.RequiresReconciliation = true
	}
	if v.RequiresReconciliation {
		v.FundingHoldMinor = max(int64(0), v.BalanceMinor)
		v.AvailableMinor = 0
	}
	return v, nil
}

func (s *Service) Account(ctx context.Context, scope Scope) (Account, error) {
	if ctx == nil || !validScope(scope) {
		return Account{}, ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	tx, err := s.begin(ctx, scope)
	if err != nil {
		return Account{}, err
	}
	defer tx.Rollback(ctx)
	v, err := account(ctx, tx, scope)
	if err != nil {
		return v, err
	}
	rows, err := tx.Query(ctx, entrySelect+` WHERE tenant_id=$1 AND country=$2 AND customer_identity_id=$3 AND currency=$4 ORDER BY sequence DESC LIMIT 100`, scope.TenantID, scope.Country, scope.CustomerID, currency(scope))
	if err != nil {
		return v, err
	}
	for rows.Next() {
		e, err := scanEntry(rows)
		if err != nil {
			rows.Close()
			return v, err
		}
		v.Entries = append(v.Entries, e)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return v, err
	}
	return v, tx.Commit(ctx)
}

const entrySelect = `SELECT id::text,entry_type,delta_minor,balance_after_minor,currency,source_kind,source_reference,COALESCE(topup_id::text,''),COALESCE(reservation_id::text,''),COALESCE(debit_entry_id::text,''),created_at FROM wallet.cash_ledger_entries `

func scanEntry(row pgx.Row) (Entry, error) {
	var v Entry
	err := row.Scan(&v.ID, &v.Type, &v.DeltaMinor, &v.BalanceAfterMinor, &v.Currency, &v.Source.Kind, &v.Source.ID, &v.TopupID, &v.ReservationID, &v.DebitEntryID, &v.CreatedAt)
	return v, err
}

const reservationSelect = `SELECT id::text,source_kind,source_reference,amount_minor,currency,state FROM wallet.cash_reservations `

func scanReservation(row pgx.Row) (Reservation, error) {
	var v Reservation
	err := row.Scan(&v.ID, &v.Source.Kind, &v.Source.ID, &v.Amount.AmountMinor, &v.Amount.Currency, &v.State)
	return v, err
}

func command(ctx context.Context, tx pgx.Tx, scope Scope, key, hash string, out any) (bool, error) {
	var raw []byte
	var previous string
	err := tx.QueryRow(ctx, `SELECT fingerprint,result FROM wallet.cash_commands WHERE tenant_id=$1 AND country=$2 AND customer_identity_id=$3 AND idempotency_key=$4`, scope.TenantID, scope.Country, scope.CustomerID, key).Scan(&previous, &raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if previous != hash {
		return false, ErrConflict
	}
	if json.Unmarshal(raw, out) != nil {
		return false, ErrReview
	}
	return true, nil
}
func (s *Service) saveCommand(ctx context.Context, tx pgx.Tx, scope Scope, key, hash string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO wallet.cash_commands(tenant_id,country,customer_identity_id,idempotency_key,fingerprint,result,created_at) VALUES($1,$2,$3,$4,$5,$6,$7)`, scope.TenantID, scope.Country, scope.CustomerID, key, hash, raw, s.clock().UTC())
	return err
}
func (s *Service) post(ctx context.Context, tx pgx.Tx, scope Scope, e Entry) (Entry, error) {
	return s.postAt(ctx, tx, scope, e, s.clock().UTC())
}
func (s *Service) postAt(ctx context.Context, tx pgx.Tx, scope Scope, e Entry, at time.Time) (Entry, error) {
	var balance int64
	if err := tx.QueryRow(ctx, `SELECT balance_minor FROM wallet.cash_accounts WHERE tenant_id=$1 AND country=$2 AND customer_identity_id=$3 AND currency=$4`, scope.TenantID, scope.Country, scope.CustomerID, currency(scope)).Scan(&balance); err != nil {
		return e, err
	}
	if e.DeltaMinor == 0 || e.DeltaMinor > 0 && balance > financial.MaxSafeMinor-e.DeltaMinor || e.DeltaMinor < 0 && balance < -financial.MaxSafeMinor-e.DeltaMinor {
		return e, ErrReview
	}
	e.ID = uuid.NewString()
	e.BalanceAfterMinor = balance + e.DeltaMinor
	e.Currency = currency(scope)
	e.CreatedAt = at
	_, err := tx.Exec(ctx, `INSERT INTO wallet.cash_ledger_entries(id,tenant_id,country,customer_identity_id,currency,entry_type,delta_minor,balance_after_minor,source_kind,source_reference,topup_id,reservation_id,debit_entry_id,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,NULLIF($11,'')::uuid,NULLIF($12,'')::uuid,NULLIF($13,'')::uuid,$14)`, e.ID, scope.TenantID, scope.Country, scope.CustomerID, e.Currency, e.Type, e.DeltaMinor, e.BalanceAfterMinor, e.Source.Kind, e.Source.ID, e.TopupID, e.ReservationID, e.DebitEntryID, e.CreatedAt)
	if err != nil {
		return e, err
	}
	_, err = tx.Exec(ctx, `UPDATE wallet.cash_accounts SET balance_minor=$5,revision=revision+1,updated_at=$6 WHERE tenant_id=$1 AND country=$2 AND customer_identity_id=$3 AND currency=$4`, scope.TenantID, scope.Country, scope.CustomerID, e.Currency, e.BalanceAfterMinor, e.CreatedAt)
	return e, err
}

// Reserve, Commit, Release and Refund are internal purchase authority methods;
// no public endpoint accepts an arbitrary credit or debit command.
func (s *Service) Reserve(ctx context.Context, scope Scope, key string, source Source, amount payment.Money) (Reservation, bool, error) {
	return s.reserve(ctx, scope, key, source, amount, nil)
}
func (s *Service) reserve(ctx context.Context, scope Scope, key string, source Source, amount payment.Money, expiresAt *time.Time) (Reservation, bool, error) {
	if ctx == nil || !validScope(scope) || !validKey(key) || !validSource(source) || !validMoney(scope, amount) {
		return Reservation{}, false, ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	tx, err := s.begin(ctx, scope)
	if err != nil {
		return Reservation{}, false, err
	}
	defer tx.Rollback(ctx)
	hash := fingerprint([]any{"RESERVE", source, amount})
	if expiresAt != nil {
		hash = fingerprint([]any{"RESERVE_BEFORE", source, amount, *expiresAt})
	}
	var v Reservation
	if replay, err := command(ctx, tx, scope, key, hash, &v); replay || err != nil {
		return v, replay, err
	}
	prior, err := scanReservation(tx.QueryRow(ctx, reservationSelect+` WHERE tenant_id=$1 AND country=$2 AND customer_identity_id=$3 AND source_kind=$4 AND source_reference=$5`, scope.TenantID, scope.Country, scope.CustomerID, source.Kind, source.ID))
	if err == nil {
		if prior.Amount != amount || prior.State == "RELEASED" {
			return v, false, ErrConflict
		}
		v = prior
		deadline, e := s.purchaseDeadline(ctx, tx, scope, v.ID)
		if e != nil {
			return v, false, e
		}
		if expiresAt != nil && (deadline == nil || !deadline.Equal(*expiresAt)) {
			return v, false, ErrConflict
		}
		v.AuthorizedUntil = deadline
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return v, false, err
	} else {
		if expiresAt != nil && !s.clock().Before(*expiresAt) {
			return v, false, ErrExpired
		}
		a, e := account(ctx, tx, scope)
		if e != nil {
			return v, false, e
		}
		if a.RequiresReconciliation {
			return v, false, ErrReview
		}
		if a.AvailableMinor < amount.AmountMinor {
			return v, false, ErrInsufficient
		}
		v = Reservation{ID: uuid.NewString(), Source: source, Amount: amount, State: "RESERVED"}
		now := s.clock().UTC()
		if expiresAt != nil && !now.Before(*expiresAt) {
			return v, false, ErrExpired
		}
		_, err = tx.Exec(ctx, `INSERT INTO wallet.cash_reservations(id,tenant_id,country,customer_identity_id,currency,source_kind,source_reference,amount_minor,state,created_at,updated_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,'RESERVED',$9,$9)`, v.ID, scope.TenantID, scope.Country, scope.CustomerID, amount.Currency, source.Kind, source.ID, amount.AmountMinor, now)
		if err != nil {
			return v, false, err
		}
		if expiresAt != nil {
			result, e := tx.Exec(ctx, `INSERT INTO wallet.cash_reservation_authorizations(reservation_id,tenant_id,country,customer_identity_id,expires_at,created_at) SELECT $1,$2,$3,$4,$5,$6 WHERE clock_timestamp()<$5`, v.ID, scope.TenantID, scope.Country, scope.CustomerID, *expiresAt, now)
			if e != nil {
				return v, false, e
			}
			if result.RowsAffected() != 1 {
				return v, false, ErrExpired
			}
			v.AuthorizedUntil = expiresAt
		}
	}
	if err = s.saveCommand(ctx, tx, scope, key, hash, v); err != nil {
		return v, false, err
	}
	return v, false, tx.Commit(ctx)
}

func (s *Service) Commit(ctx context.Context, scope Scope, key, reservationID string) (Entry, bool, error) {
	return s.commit(ctx, scope, key, reservationID, nil)
}
func (s *Service) commit(ctx context.Context, scope Scope, key, reservationID string, expiresAt *time.Time) (Entry, bool, error) {
	if ctx == nil || !validScope(scope) || !validKey(key) || !validID(reservationID) {
		return Entry{}, false, ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	tx, err := s.begin(ctx, scope)
	if err != nil {
		return Entry{}, false, err
	}
	defer tx.Rollback(ctx)
	hash := fingerprint([]string{"COMMIT", reservationID})
	if expiresAt != nil {
		hash = fingerprint([]any{"COMMIT_BEFORE", reservationID, *expiresAt})
	}
	var e Entry
	if replay, err := command(ctx, tx, scope, key, hash, &e); replay || err != nil {
		return e, replay, err
	}
	r, err := scanReservation(tx.QueryRow(ctx, reservationSelect+` WHERE id=$1 AND tenant_id=$2 AND country=$3 AND customer_identity_id=$4`, reservationID, scope.TenantID, scope.Country, scope.CustomerID))
	if errors.Is(err, pgx.ErrNoRows) {
		return e, false, ErrNotFound
	}
	if err != nil {
		return e, false, err
	}
	if r.State == "RELEASED" {
		return e, false, ErrConflict
	}
	deadline, err := s.purchaseDeadline(ctx, tx, scope, r.ID)
	if err != nil {
		return e, false, err
	}
	if expiresAt != nil && (deadline == nil || !deadline.Equal(*expiresAt)) {
		return e, false, ErrConflict
	}
	if r.State == "COMMITTED" {
		e, err = scanEntry(tx.QueryRow(ctx, entrySelect+` WHERE reservation_id=$1`, r.ID))
	} else {
		a, check := account(ctx, tx, scope)
		if check != nil {
			return e, false, check
		}
		if a.RequiresReconciliation {
			return e, false, ErrReview
		}
		// All reservations must still be backed before any one is committed.
		if a.BalanceMinor < a.ReservedMinor {
			return e, false, ErrInsufficient
		}
		at := s.clock().UTC()
		if deadline != nil && !at.Before(*deadline) {
			return e, false, ErrExpired
		}
		e, err = s.postAt(ctx, tx, scope, Entry{Type: "DEBIT", DeltaMinor: -r.Amount.AmountMinor, Source: r.Source, ReservationID: r.ID}, at)
		if err == nil {
			_, err = tx.Exec(ctx, `UPDATE wallet.cash_reservations SET state='COMMITTED',updated_at=$2 WHERE id=$1`, r.ID, s.clock().UTC())
		}
	}
	if err != nil {
		return e, false, cashDeadlineError(err)
	}
	if err = s.saveCommand(ctx, tx, scope, key, hash, e); err != nil {
		return e, false, err
	}
	return e, false, tx.Commit(ctx)
}
func (s *Service) Release(ctx context.Context, scope Scope, key, reservationID string) (Reservation, bool, error) {
	if ctx == nil || !validScope(scope) || !validKey(key) || !validID(reservationID) {
		return Reservation{}, false, ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	tx, err := s.begin(ctx, scope)
	if err != nil {
		return Reservation{}, false, err
	}
	defer tx.Rollback(ctx)
	hash := fingerprint([]string{"RELEASE", reservationID})
	var r Reservation
	if replay, err := command(ctx, tx, scope, key, hash, &r); replay || err != nil {
		return r, replay, err
	}
	r, err = scanReservation(tx.QueryRow(ctx, reservationSelect+` WHERE id=$1 AND tenant_id=$2 AND country=$3 AND customer_identity_id=$4`, reservationID, scope.TenantID, scope.Country, scope.CustomerID))
	if errors.Is(err, pgx.ErrNoRows) {
		return r, false, ErrNotFound
	}
	if err != nil {
		return r, false, err
	}
	if r.State == "COMMITTED" {
		return r, false, ErrConflict
	}
	r.State = "RELEASED"
	_, err = tx.Exec(ctx, `UPDATE wallet.cash_reservations SET state='RELEASED',updated_at=$2 WHERE id=$1`, r.ID, s.clock().UTC())
	if err != nil {
		return r, false, err
	}
	if err = s.saveCommand(ctx, tx, scope, key, hash, r); err != nil {
		return r, false, err
	}
	return r, false, tx.Commit(ctx)
}
func (s *Service) Refund(ctx context.Context, scope Scope, key, debitID string, source Source, amount payment.Money) (Entry, bool, error) {
	if ctx == nil || !validScope(scope) || !validKey(key) || !validID(debitID) || !validSource(source) || !validMoney(scope, amount) {
		return Entry{}, false, ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	tx, err := s.begin(ctx, scope)
	if err != nil {
		return Entry{}, false, err
	}
	defer tx.Rollback(ctx)
	hash := fingerprint([]any{"REFUND", debitID, source, amount})
	var e Entry
	if replay, err := command(ctx, tx, scope, key, hash, &e); replay || err != nil {
		return e, replay, err
	}
	d, err := scanEntry(tx.QueryRow(ctx, entrySelect+` WHERE id=$1 AND tenant_id=$2 AND country=$3 AND customer_identity_id=$4`, debitID, scope.TenantID, scope.Country, scope.CustomerID))
	if errors.Is(err, pgx.ErrNoRows) {
		return e, false, ErrNotFound
	}
	if err != nil {
		return e, false, err
	}
	if d.Type != "DEBIT" || d.Source != source || d.Currency != amount.Currency {
		return e, false, ErrInvalid
	}
	var refunded int64
	if err = tx.QueryRow(ctx, `SELECT COALESCE(sum(delta_minor),0) FROM wallet.cash_ledger_entries WHERE debit_entry_id=$1 AND entry_type='REFUND'`, debitID).Scan(&refunded); err != nil {
		return e, false, err
	}
	if amount.AmountMinor > -d.DeltaMinor-refunded {
		return e, false, ErrConflict
	}
	e, err = s.post(ctx, tx, scope, Entry{Type: "REFUND", DeltaMinor: amount.AmountMinor, Source: source, DebitEntryID: debitID})
	if err != nil {
		return e, false, err
	}
	if err = s.saveCommand(ctx, tx, scope, key, hash, e); err != nil {
		return e, false, err
	}
	return e, false, tx.Commit(ctx)
}

// LookupPurchase recovers effects by the immutable source identity before an
// orchestration retries or compensates them. It never creates a reservation.
func (s *Service) LookupPurchase(ctx context.Context, scope Scope, source Source) (Reservation, *Entry, bool, error) {
	if ctx == nil || !validScope(scope) || !validSource(source) {
		return Reservation{}, nil, false, ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	tx, err := s.begin(ctx, scope)
	if err != nil {
		return Reservation{}, nil, false, err
	}
	defer tx.Rollback(ctx)
	r, err := scanReservation(tx.QueryRow(ctx, reservationSelect+` WHERE tenant_id=$1 AND country=$2 AND customer_identity_id=$3 AND source_kind=$4 AND source_reference=$5`, scope.TenantID, scope.Country, scope.CustomerID, source.Kind, source.ID))
	if errors.Is(err, pgx.ErrNoRows) {
		return r, nil, false, nil
	}
	if err != nil {
		return r, nil, false, err
	}
	if r.AuthorizedUntil, err = s.purchaseDeadline(ctx, tx, scope, r.ID); err != nil {
		return r, nil, false, err
	}
	var debit *Entry
	if r.State == "COMMITTED" {
		e, err := scanEntry(tx.QueryRow(ctx, entrySelect+` WHERE reservation_id=$1 AND tenant_id=$2 AND country=$3 AND customer_identity_id=$4 AND entry_type='DEBIT'`, r.ID, scope.TenantID, scope.Country, scope.CustomerID))
		if err != nil {
			return r, nil, false, err
		}
		if e.Source != source || e.Currency != r.Amount.Currency || e.DeltaMinor != -r.Amount.AmountMinor {
			return r, nil, false, ErrReview
		}
		debit = &e
		if err = tx.QueryRow(ctx, `SELECT COALESCE(sum(delta_minor),0) FROM wallet.cash_ledger_entries WHERE debit_entry_id=$1 AND entry_type='REFUND'`, e.ID).Scan(&r.RefundedMinor); err != nil {
			return r, nil, false, err
		}
	}
	return r, debit, true, tx.Commit(ctx)
}
