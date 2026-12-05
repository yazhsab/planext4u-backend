package bookingbalance

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/financial"
	"github.com/yazhsab/planext4u-backend/internal/payment"
)

type Service struct {
	pool          *pgxpool.Pool
	payments      PaymentService
	clock         func() time.Time
	payer         func(context.Context, Scope) (payment.Payer, error)
	walletDeposit func(context.Context, Scope, string) error
	cash          monetaryWallet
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

// A wallet-funded advance additionally requires live original debit authority.
func (s *Service) SetWalletDepositValidator(f func(context.Context, Scope, string) error) {
	s.walletDeposit = f
}
func (s *Service) Ready(ctx context.Context) error {
	var ready bool
	if err := s.pool.QueryRow(ctx, `SELECT to_regclass('payment.hosted_initialization_authority') IS NOT NULL AND to_regclass('booking.purchased_booking_terms') IS NOT NULL AND to_regclass('booking.final_balance_intents') IS NOT NULL AND to_regclass('booking.franchise_final_balance_receipts') IS NOT NULL AND to_regclass('wallet.franchise_debit_receipts') IS NOT NULL`).Scan(&ready); err != nil {
		return err
	}
	if !ready {
		return ErrIncomplete
	}
	return nil
}
func validScope(v Scope) bool {
	return validID(v.TenantID) && validID(v.CustomerID) && (v.Country == "IN" || v.Country == "NG")
}
func validID(v string) bool {
	id, err := uuid.Parse(v)
	return err == nil && id != uuid.Nil && id.String() == v
}
func validKey(v string) bool { return regexp.MustCompile(`^[A-Za-z0-9._:-]{8,128}$`).MatchString(v) }
func eligible(status string) bool {
	switch status {
	case "REQUESTED", "ACCEPTED", "PROVIDER_EN_ROUTE", "ARRIVED", "START_OTP_REQUIRED", "IN_PROGRESS", "COMPLETION_EVIDENCE_REQUIRED", "COMPLETED_PENDING_CONFIRMATION", "COMPLETED", "RESCHEDULE_REQUESTED":
		return true
	}
	return false
}
func review(status string) bool {
	return status == "DISPUTED" || status == "CUSTOMER_NO_SHOW" || status == "PROVIDER_NO_SHOW"
}
func method(country string) payment.Method {
	if country == "IN" {
		return payment.MethodRazorpay
	}
	return payment.MethodPaystack
}
func payScope(v Scope) payment.Scope {
	return payment.Scope{TenantID: v.TenantID, Country: v.Country, CustomerID: v.CustomerID}
}
func balanceKey(v intent) string { return "booking-balance-" + v.ID }
func digest(v string) string     { sum := sha256.Sum256([]byte(v)); return hex.EncodeToString(sum[:]) }

func loadBooking(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, scope Scope, id string) (bookingFact, error) {
	v := bookingFact{ID: id, Scope: scope}
	var purchased bool
	err := q.QueryRow(ctx, `SELECT b.revision,b.status,b.price_minor,b.amount_due_minor,b.currency,b.payment_id::text,COALESCE(b.payment_snapshot->>'method',''),p.terms_valid FROM booking.bookings b JOIN booking.purchased_booking_terms p ON p.id=b.id WHERE b.id=$1 AND b.tenant_id=$2 AND b.country=$3 AND b.customer_identity_id=$4`, id, scope.TenantID, scope.Country, scope.CustomerID).Scan(&v.Revision, &v.Status, &v.Price, &v.Advance, &v.Currency, &v.PaymentID, &v.Method, &purchased)
	if errors.Is(err, pgx.ErrNoRows) {
		return v, ErrNotFound
	}
	if err != nil {
		return v, err
	}
	if !purchased || v.Price <= 0 || v.Price > financial.MaxSafeMinor || v.Advance <= 0 || v.Advance > v.Price || v.Currency != map[string]string{"IN": "INR", "NG": "NGN"}[scope.Country] {
		return v, ErrIncomplete
	}
	return v, nil
}
func (s *Service) deposit(ctx context.Context, query bookingDepositQuery, v bookingFact) error {
	p, err := s.payments.Get(payScope(v.Scope), v.PaymentID)
	if err != nil {
		return err
	}
	if reviewed, err := s.verifyReviewedDeposit(ctx, query, v, p); reviewed || err != nil {
		return err
	}
	if p.ID != v.PaymentID || p.OrderReference != v.ID || p.Method != v.Method || p.Amount != (payment.Money{AmountMinor: v.Advance, Currency: v.Currency}) || !captured(p.Status) {
		return ErrIncomplete
	}
	if p.Method == payment.MethodWallet {
		if s.walletDeposit != nil {
			return s.walletDeposit(ctx, v.Scope, v.ID)
		}
		return s.verifyWalletDeposit(ctx, query, v)
	}
	return nil
}
func captured(v payment.Status) bool {
	return v == payment.StatusCaptured || v == payment.StatusReconciled
}

func (s *Service) verifyWalletDeposit(ctx context.Context, query bookingDepositQuery, f bookingFact) error {
	var raw, progress []byte
	err := query.QueryRow(ctx, `SELECT authorized_terms,progress FROM booking.creation_intents WHERE id=$1 AND tenant_id=$2 AND country=$3 AND customer_identity_id=$4 AND state='COMPLETED'`, f.ID, f.Scope.TenantID, f.Scope.Country, f.Scope.CustomerID).Scan(&raw, &progress)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrIncomplete
	}
	if err != nil {
		return err
	}
	var terms struct {
		ID     string
		Scope  Scope
		Policy struct{ WalletPointValueMinor int64 }
		Amount payment.Money
	}
	var effect struct{ WalletDebitID, PaymentID string }
	if json.Unmarshal(raw, &terms) != nil || json.Unmarshal(progress, &effect) != nil || terms.ID != f.ID || terms.Scope != f.Scope || terms.Policy.WalletPointValueMinor < 1 || terms.Amount != (payment.Money{AmountMinor: f.Advance, Currency: f.Currency}) || effect.PaymentID != f.PaymentID || uuid.Validate(effect.WalletDebitID) != nil {
		return ErrIncomplete
	}
	points := f.Advance / terms.Policy.WalletPointValueMinor
	if f.Advance%terms.Policy.WalletPointValueMinor != 0 {
		points++
	}
	var verified bool
	err = query.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM wallet.franchise_debit_receipts w JOIN booking.bookings b ON b.wallet_debit_entry_id=w.id
 WHERE b.id=$1 AND b.tenant_id=$2 AND b.country=$3 AND b.customer_identity_id=$4 AND w.id=$5 AND w.tenant_id=$2 AND w.country=$3 AND w.customer_identity_id=$4 AND w.source_reference=$1::text AND w.points=$6 AND w.unreversed)`, f.ID, f.Scope.TenantID, f.Scope.Country, f.Scope.CustomerID, effect.WalletDebitID, points).Scan(&verified)
	if err != nil {
		return err
	}
	if !verified {
		return ErrIncomplete
	}
	return nil
}

const selectIntent = `SELECT id::text,idempotency_key,fingerprint,booking_id::text,tenant_id::text,country,customer_identity_id::text,authorized_revision,original_payment_id::text,original_payment_method,price_minor,advance_minor,currency,payment_method,state,COALESCE(payment_id::text,''),expires_at FROM booking.final_balance_intents `

func scan(row pgx.Row) (intent, error) {
	var v intent
	err := row.Scan(&v.ID, &v.Key, &v.Fingerprint, &v.Fact.ID, &v.Fact.Scope.TenantID, &v.Fact.Scope.Country, &v.Fact.Scope.CustomerID, &v.Fact.Revision, &v.Fact.PaymentID, &v.Fact.Method, &v.Fact.Price, &v.Fact.Advance, &v.Fact.Currency, &v.Method, &v.State, &v.PaymentID, &v.ExpiresAt)
	return v, err
}
func (s *Service) Collect(ctx context.Context, scope Scope, key, id string, r Request) (View, bool, error) {
	if ctx == nil || !validScope(scope) || !validKey(key) || !validID(id) || r.ExpectedRevision < 1 || r.PaymentMethod != method(scope.Country) {
		return View{}, false, ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	fingerprint := digest(fmt.Sprintf("%s:%d:%s", id, r.ExpectedRevision, r.PaymentMethod))
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return View{}, false, err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "booking-balance:"+scope.TenantID+":"+scope.Country+":"+id); err != nil {
		return View{}, false, err
	}
	previous, err := scan(tx.QueryRow(ctx, selectIntent+`WHERE tenant_id=$1 AND country=$2 AND customer_identity_id=$3 AND idempotency_key=$4`, scope.TenantID, scope.Country, scope.CustomerID, key))
	if err == nil {
		if previous.Fingerprint != fingerprint {
			return View{}, false, ErrConflict
		}
		if err = tx.Commit(ctx); err != nil {
			return View{}, false, err
		}
		view, err := s.resume(ctx, previous, true)
		return view, true, err
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return View{}, false, err
	}
	fact, err := loadBooking(ctx, tx, scope, id)
	if err != nil {
		return View{}, false, err
	}
	if fact.Revision != r.ExpectedRevision || !eligible(fact.Status) || fact.Price == fact.Advance {
		return View{}, false, ErrConflict
	}
	if err = s.deposit(ctx, tx, fact); err != nil {
		return View{}, false, err
	}
	var active bool
	if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM booking.final_balance_intents WHERE tenant_id=$1 AND country=$2 AND booking_id=$3 AND state NOT IN ('CANCELLED','EXPIRED','FAILED','REFUNDED','LATE_REFUND_PENDING'))`, scope.TenantID, scope.Country, id).Scan(&active); err != nil {
		return View{}, false, err
	}
	if active {
		return View{}, false, ErrConflict
	}
	now := s.clock().UTC()
	v := intent{ID: uuid.NewString(), Key: key, Fingerprint: fingerprint, Fact: fact, Method: r.PaymentMethod, State: "AUTHORIZED", ExpiresAt: now.Add(15 * time.Minute)}
	_, err = tx.Exec(ctx, `INSERT INTO booking.final_balance_intents(id,tenant_id,country,customer_identity_id,booking_id,idempotency_key,fingerprint,authorized_revision,original_payment_id,original_payment_method,price_minor,advance_minor,amount_minor,currency,payment_method,state,expires_at,next_attempt_at,created_at,updated_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,'AUTHORIZED',$16,$17,$17,$17)`, v.ID, scope.TenantID, scope.Country, scope.CustomerID, id, key, fingerprint, fact.Revision, fact.PaymentID, fact.Method, fact.Price, fact.Advance, fact.Price-fact.Advance, fact.Currency, r.PaymentMethod, v.ExpiresAt, now)
	if err != nil {
		return View{}, false, err
	}
	if err = tx.Commit(ctx); err != nil {
		return View{}, false, err
	}
	view, err := s.resume(ctx, v, true)
	return view, false, err
}

func (s *Service) Get(ctx context.Context, scope Scope, id string) (View, error) {
	if ctx == nil || !validScope(scope) || !validID(id) {
		return View{}, ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	fact, err := loadBooking(ctx, s.pool, scope, id)
	if err != nil {
		return View{}, err
	}
	v, err := scan(s.pool.QueryRow(ctx, selectIntent+`WHERE tenant_id=$1 AND country=$2 AND customer_identity_id=$3 AND booking_id=$4 ORDER BY authorization_sequence DESC LIMIT 1`, scope.TenantID, scope.Country, scope.CustomerID, id))
	if err == nil {
		return s.resume(ctx, v, false)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return View{}, err
	}
	view := baseView(fact)
	if fact.Price == fact.Advance {
		view.State = "NOT_REQUIRED"
		return view, nil
	}
	view.State = "AVAILABLE"
	if !eligible(fact.Status) {
		view.State = "UNAVAILABLE"
		return view, nil
	}
	if err = s.deposit(ctx, s.pool, fact); err != nil {
		view.State = "DEPOSIT_REVIEW_REQUIRED"
		return view, nil
	}
	view.AllowedMethods = []payment.Method{method(scope.Country)}
	return view, nil
}
func baseView(f bookingFact) View {
	return View{BookingID: f.ID, BookingRevision: f.Revision, Price: payment.Money{AmountMinor: f.Price, Currency: f.Currency}, Advance: payment.Money{AmountMinor: f.Advance, Currency: f.Currency}, Balance: payment.Money{AmountMinor: f.Price - f.Advance, Currency: f.Currency}, AllowedMethods: []payment.Method{}}
}
