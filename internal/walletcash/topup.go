package walletcash

import (
	"context"
	"errors"
	"net/mail"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/payment"
)

type topupIntent struct {
	Topup
	Scope            Scope
	Method           payment.Method
	PaymentID, Hash  string
	RefundAuthorized int64
}

const topupSelect = `SELECT id::text,tenant_id::text,country,customer_identity_id::text,amount_minor,currency,payment_method,COALESCE(payment_id::text,''),fingerprint,state,credited_minor,refunded_minor,refund_authorized_minor,expires_at,created_at FROM wallet.cash_topup_intents `

func scanTopup(row pgx.Row) (topupIntent, error) {
	var v topupIntent
	err := row.Scan(&v.ID, &v.Scope.TenantID, &v.Scope.Country, &v.Scope.CustomerID, &v.Amount.AmountMinor, &v.Amount.Currency, &v.Method, &v.PaymentID, &v.Hash, &v.State, &v.CreditedMinor, &v.RefundedMinor, &v.RefundAuthorized, &v.ExpiresAt, &v.CreatedAt)
	return v, err
}
func topupKey(id string) string { return "cash-topup-" + id }

func (s *Service) CreateTopup(ctx context.Context, scope Scope, key string, r TopupRequest) (Topup, bool, error) {
	if ctx == nil || !validScope(scope) || !validKey(key) || !validMoney(scope, payment.Money{AmountMinor: r.AmountMinor, Currency: r.Currency}) || r.PaymentMethod != provider(scope) {
		return Topup{}, false, ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	tx, err := s.begin(ctx, scope)
	if err != nil {
		return Topup{}, false, err
	}
	defer tx.Rollback(ctx)
	hash := fingerprint(r)
	v, err := scanTopup(tx.QueryRow(ctx, topupSelect+` WHERE tenant_id=$1 AND country=$2 AND customer_identity_id=$3 AND idempotency_key=$4`, scope.TenantID, scope.Country, scope.CustomerID, key))
	replay := err == nil
	if err == nil {
		if v.Hash != hash {
			return Topup{}, false, ErrConflict
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return Topup{}, false, err
	} else {
		now := s.clock().UTC()
		v = topupIntent{Topup: Topup{ID: uuid.NewString(), Amount: payment.Money{AmountMinor: r.AmountMinor, Currency: r.Currency}, State: "AUTHORIZED", ExpiresAt: now.Add(15 * time.Minute), CreatedAt: now}, Scope: scope, Method: r.PaymentMethod, Hash: hash}
		_, err = tx.Exec(ctx, `INSERT INTO wallet.cash_topup_intents(id,tenant_id,country,customer_identity_id,idempotency_key,fingerprint,amount_minor,currency,payment_method,state,expires_at,next_attempt_at,created_at,updated_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,'AUTHORIZED',$10,$11,$11,$11)`, v.ID, scope.TenantID, scope.Country, scope.CustomerID, key, hash, r.AmountMinor, r.Currency, r.PaymentMethod, v.ExpiresAt, now)
		if err != nil {
			return v.Topup, false, err
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return v.Topup, replay, err
	}
	result, err := s.resume(ctx, v, true)
	return result, replay, err
}
func (s *Service) GetTopup(ctx context.Context, scope Scope, id string) (Topup, error) {
	if ctx == nil || !validScope(scope) || !validID(id) {
		return Topup{}, ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	v, err := scanTopup(s.pool.QueryRow(ctx, topupSelect+` WHERE id=$1 AND tenant_id=$2 AND country=$3 AND customer_identity_id=$4`, id, scope.TenantID, scope.Country, scope.CustomerID))
	if errors.Is(err, pgx.ErrNoRows) {
		return Topup{}, ErrNotFound
	}
	if err != nil {
		return Topup{}, err
	}
	return s.resume(ctx, v, false)
}
func (s *Service) ListTopups(ctx context.Context, scope Scope) ([]Topup, error) {
	if ctx == nil || !validScope(scope) {
		return nil, ErrInvalid
	}
	rows, err := s.pool.Query(ctx, topupSelect+` WHERE tenant_id=$1 AND country=$2 AND customer_identity_id=$3 ORDER BY created_at DESC,id DESC LIMIT 50`, scope.TenantID, scope.Country, scope.CustomerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Topup{}
	for rows.Next() {
		v, err := scanTopup(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v.Topup)
	}
	return out, rows.Err()
}

type fundingFact struct {
	Ref               string
	Method            payment.Method
	Status            payment.Status
	Amount            payment.Money
	Refunded, Pending int64
}

func funding(ctx context.Context, tx pgx.Tx, v topupIntent) (fundingFact, error) {
	var f fundingFact
	err := tx.QueryRow(ctx, `SELECT order_reference,method,status,amount_minor,currency,refunded_minor,pending_refund_minor FROM payment.cash_wallet_funding_facts WHERE id=$1 AND tenant_id=$2 AND country=$3 AND customer_identity_id=$4`, v.PaymentID, v.Scope.TenantID, v.Scope.Country, v.Scope.CustomerID).Scan(&f.Ref, &f.Method, &f.Status, &f.Amount.AmountMinor, &f.Amount.Currency, &f.Refunded, &f.Pending)
	if errors.Is(err, pgx.ErrNoRows) {
		return f, ErrReview
	}
	if err != nil {
		return f, err
	}
	if f.Ref != topupKey(v.ID) || f.Method != v.Method || f.Amount != v.Amount || f.Refunded < 0 || f.Pending < 0 || f.Refunded > v.Amount.AmountMinor || f.Pending > v.Amount.AmountMinor-f.Refunded {
		return f, ErrReview
	}
	return f, nil
}
func (s *Service) saveTopup(ctx context.Context, tx pgx.Tx, v topupIntent) error {
	var next any
	if v.State == "AUTHORIZED" || v.State == "PAYMENT_PENDING" || v.State == "REFUND_PENDING" || v.State == "REQUIRES_REVIEW" {
		next = s.clock().UTC().Add(30 * time.Second)
	}
	_, err := tx.Exec(ctx, `UPDATE wallet.cash_topup_intents SET payment_id=NULLIF($2,'')::uuid,state=$3,credited_minor=$4,refunded_minor=$5,refund_authorized_minor=$6,next_attempt_at=$7,updated_at=$8 WHERE id=$1`, v.ID, v.PaymentID, v.State, v.CreditedMinor, v.RefundedMinor, v.RefundAuthorized, next, s.clock().UTC())
	return err
}
func (s *Service) resume(ctx context.Context, old topupIntent, effects bool) (Topup, error) {
	tx, err := s.begin(ctx, old.Scope)
	if err != nil {
		return old.Topup, err
	}
	defer tx.Rollback(ctx)
	v, err := scanTopup(tx.QueryRow(ctx, topupSelect+` WHERE id=$1 AND tenant_id=$2 AND country=$3 AND customer_identity_id=$4 FOR UPDATE`, old.ID, old.Scope.TenantID, old.Scope.Country, old.Scope.CustomerID))
	if err != nil {
		return old.Topup, err
	}
	p, found, err := s.payments.FindPaymentByCommand(ctx, payScope(v.Scope), topupKey(v.ID))
	if err != nil {
		return v.Topup, ErrPending
	}
	if found {
		if !validID(p.ID) || v.PaymentID != "" && v.PaymentID != p.ID || p.OrderReference != topupKey(v.ID) || p.Method != v.Method || p.Amount != v.Amount {
			return v.Topup, ErrReview
		}
		v.PaymentID = p.ID
	} else if v.PaymentID != "" {
		return v.Topup, ErrReview
	}
	now := s.clock().UTC()
	if !found {
		switch {
		case v.State == "EXPIRED" || v.State == "CANCELLED" || v.State == "FAILED" || v.State == "REFUNDED":
		case !now.Before(v.ExpiresAt):
			v.State = "EXPIRED"
		case effects:
			if s.payer == nil {
				return v.Topup, ErrPending
			}
			payer, e := s.payer(ctx, v.Scope)
			if e != nil {
				return v.Topup, ErrPending
			}
			if v.Method == payment.MethodPaystack {
				address, e := mail.ParseAddress(payer.Email)
				if e != nil || address.Address != payer.Email || len(payer.Email) > 254 {
					return v.Topup, ErrInvalid
				}
			}
			if !s.clock().UTC().Before(v.ExpiresAt) {
				v.State = "EXPIRED"
				break
			}
			p, _, err = s.payments.CreateWithPayerBefore(ctx, payScope(v.Scope), topupKey(v.ID), topupKey(v.ID), v.Method, v.Amount, payer, v.ExpiresAt)
			if p.ID == "" {
				if e := s.saveTopup(ctx, tx, v); e != nil {
					return v.Topup, e
				}
				if e := tx.Commit(ctx); e != nil {
					return v.Topup, e
				}
				return v.Topup, ErrPending
			}
			if !validID(p.ID) || p.OrderReference != topupKey(v.ID) || p.Method != v.Method || p.Amount != v.Amount {
				return v.Topup, ErrReview
			}
			v.PaymentID = p.ID
			found = true
		}
	}
	refund := false
	if found {
		v.Payment = &p
		f, e := funding(ctx, tx, v)
		if e != nil {
			v.State = "REQUIRES_REVIEW"
			if err = s.saveTopup(ctx, tx, v); err != nil {
				return v.Topup, err
			}
			if err = tx.Commit(ctx); err != nil {
				return v.Topup, err
			}
			return v.Topup, e
		}
		var authorized bool
		if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM payment.hosted_initialization_authority WHERE payment_id=$1 AND tenant_id=$2 AND country=$3 AND customer_identity_id=$4 AND expires_at=$5)`, v.PaymentID, v.Scope.TenantID, v.Scope.Country, v.Scope.CustomerID, v.ExpiresAt).Scan(&authorized); err != nil {
			return v.Topup, err
		}
		terminal := !authorized || v.RefundAuthorized > 0 || v.State == "EXPIRED" || v.State == "CANCELLED" || v.State == "FAILED" || v.State == "REFUND_PENDING" || v.State == "REFUNDED" || !p.CreatedAt.Before(v.ExpiresAt)
		if v.CreditedMinor > 0 {
			if f.Refunded < v.RefundedMinor {
				v.State = "REQUIRES_REVIEW"
			} else {
				if f.Refunded > v.RefundedMinor {
					_, err = s.post(ctx, tx, v.Scope, Entry{Type: "FUNDING_REVERSAL", DeltaMinor: -(f.Refunded - v.RefundedMinor), Source: Source{Kind: "CASH_TOPUP", ID: v.ID}, TopupID: v.ID})
					if err != nil {
						return v.Topup, err
					}
					v.RefundedMinor = f.Refunded
				}
				switch {
				case f.Pending > 0:
					v.State = "REQUIRES_REVIEW"
				case f.Refunded == v.Amount.AmountMinor:
					v.State = "REFUNDED"
				case f.Status == payment.StatusCaptured || f.Status == payment.StatusReconciled || f.Status == payment.StatusRefunded && f.Refunded > 0:
					v.State = "CREDITED"
				default:
					v.State = "REQUIRES_REVIEW"
				}
			}
		} else {
			switch {
			case f.Refunded == v.Amount.AmountMinor:
				v.RefundedMinor = f.Refunded
				v.State = "REFUNDED"
				v.RefundAuthorized = 0
			case f.Refunded > 0 || f.Pending > 0:
				v.State = "REQUIRES_REVIEW"
			case f.Status == payment.StatusCaptured || f.Status == payment.StatusReconciled:
				if terminal {
					v.State = "REFUND_PENDING"
					v.RefundAuthorized = v.Amount.AmountMinor
					refund = effects
				} else {
					_, err = s.post(ctx, tx, v.Scope, Entry{Type: "FUNDING", DeltaMinor: v.Amount.AmountMinor, Source: Source{Kind: "CASH_TOPUP", ID: v.ID}, TopupID: v.ID})
					if err != nil {
						return v.Topup, err
					}
					v.CreditedMinor = v.Amount.AmountMinor
					v.State = "CREDITED"
				}
			case f.Status == payment.StatusCancelled:
				v.State = "CANCELLED"
			case f.Status == payment.StatusFailedFinal || f.Status == payment.StatusSignatureInvalid:
				v.State = "FAILED"
			default:
				if !terminal {
					v.State = "PAYMENT_PENDING"
				}
			}
		}
	}
	if err = s.saveTopup(ctx, tx, v); err != nil {
		return v.Topup, err
	}
	if err = tx.Commit(ctx); err != nil {
		return v.Topup, err
	}
	// The narrow payment refund authority is committed before payment reads it.
	// Never hold an uncommitted wallet authorization across an external refund.
	if refund {
		p, err = s.payments.RequestRefundOnce(ctx, payScope(v.Scope), v.PaymentID, v.Amount, "Expired monetary wallet funding authorization")
		if p.ID == v.PaymentID {
			v.Payment = &p
		}
		if err != nil {
			return v.Topup, ErrPending
		}
	}
	return v.Topup, nil
}

func (s *Service) Recover(ctx context.Context, limit int) (int, error) {
	if ctx == nil || limit < 1 || limit > 1000 {
		return 0, ErrInvalid
	}
	rows, err := s.pool.Query(ctx, topupSelect+` WHERE next_attempt_at<=$1 ORDER BY next_attempt_at,id LIMIT $2`, s.clock().UTC(), limit)
	if err != nil {
		return 0, err
	}
	work := []topupIntent{}
	for rows.Next() {
		v, e := scanTopup(rows)
		if e != nil {
			rows.Close()
			return 0, e
		}
		work = append(work, v)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return 0, err
	}
	for i, v := range work {
		step, cancel := context.WithTimeout(ctx, 30*time.Second)
		_, err = s.resume(step, v, true)
		cancel()
		if err != nil && !errors.Is(err, ErrPending) && !errors.Is(err, ErrReview) {
			return i, err
		}
	}
	return len(work), nil
}
func (s *Service) ApplyProviderOutcome(ctx context.Context, p payment.Payment) error {
	if ctx == nil || !validID(p.ID) {
		return ErrInvalid
	}
	rows, err := s.pool.Query(ctx, topupSelect+` WHERE payment_id=$1 OR 'cash-topup-'||id::text=$2`, p.ID, p.OrderReference)
	if err != nil {
		return err
	}
	work := []topupIntent{}
	for rows.Next() {
		v, e := scanTopup(rows)
		if e != nil {
			rows.Close()
			return e
		}
		work = append(work, v)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, v := range work {
		if _, err = s.resume(ctx, v, false); err != nil {
			return err
		}
	}
	return nil
}
