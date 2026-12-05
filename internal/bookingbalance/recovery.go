package bookingbalance

import (
	"context"
	"errors"
	"net/mail"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/payment"
)

func sameTerms(a, b bookingFact) bool {
	return a.ID == b.ID && a.Scope == b.Scope && a.Price == b.Price && a.Advance == b.Advance && a.Currency == b.Currency && a.PaymentID == b.PaymentID && a.Method == b.Method
}
func cancellation(status string) bool {
	return status == "CANCEL_REQUESTED" || status == "CANCELLED" || status == "DECLINE_REQUESTED" || status == "DECLINED"
}

// resume never creates a payment from a read. Initialization requires a durable
// customer authorization and an unexpired initialization window. An ambiguous
// existing payment is always looked up by its stable command before any effect.
func (s *Service) resume(ctx context.Context, old intent, effects bool) (View, error) {
	view := baseView(old.Fact)
	view.IntentID = old.ID
	view.State = old.State
	view.ExpiresAt = &old.ExpiresAt
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return view, err
	}
	defer tx.Rollback(ctx)
	var locked bool
	if err = tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended($1,0))`, "booking-balance:"+old.Fact.Scope.TenantID+":"+old.Fact.Scope.Country+":"+old.Fact.ID).Scan(&locked); err != nil {
		return view, err
	}
	if !locked {
		return view, ErrPending
	}
	v, err := scan(tx.QueryRow(ctx, selectIntent+`WHERE id=$1 AND tenant_id=$2 AND country=$3 AND customer_identity_id=$4 FOR UPDATE`, old.ID, old.Fact.Scope.TenantID, old.Fact.Scope.Country, old.Fact.Scope.CustomerID))
	if err != nil {
		return view, err
	}
	current, err := loadBooking(ctx, tx, v.Fact.Scope, v.Fact.ID)
	if err != nil {
		return view, err
	}
	view.BookingRevision = current.Revision
	depositErr := s.deposit(ctx, tx, current)
	if depositErr != nil && !errors.Is(depositErr, ErrIncomplete) {
		return view, ErrPending
	}
	needsReview := review(current.Status) || !sameTerms(v.Fact, current) || depositErr != nil || (!eligible(current.Status) && !cancellation(current.Status))
	stop := cancellation(current.Status)
	actual, found, err := s.payments.FindPaymentByCommand(ctx, payScope(v.Fact.Scope), balanceKey(v))
	if err != nil {
		return view, ErrPending
	}
	if found {
		if actual.ID == "" || v.PaymentID != "" && actual.ID != v.PaymentID || actual.OrderReference != balanceKey(v) || actual.Method != v.Method || actual.Amount != (payment.Money{AmountMinor: v.Fact.Price - v.Fact.Advance, Currency: v.Fact.Currency}) {
			return view, ErrIncomplete
		}
		v.PaymentID = actual.ID
	} else if v.PaymentID != "" {
		return view, ErrIncomplete
	}
	now := s.clock().UTC()
	if !found {
		switch {
		case v.State == "CANCELLED" || v.State == "EXPIRED" || v.State == "FAILED" || v.State == "REFUNDED":
			// Terminal authorizations cannot reactivate after a clock correction.
		case stop:
			v.State = "CANCELLED"
		case !now.Before(v.ExpiresAt):
			v.State = "EXPIRED"
		case needsReview:
			v.State = "REVIEW_REQUIRED"
		case effects:
			if s.payer == nil {
				return view, ErrPending
			}
			payer, e := s.payer(ctx, v.Fact.Scope)
			if e != nil {
				return view, ErrPending
			}
			if v.Method == payment.MethodPaystack {
				address, e := mail.ParseAddress(payer.Email)
				if e != nil || address.Address != payer.Email || len(payer.Email) > 254 {
					return view, ErrIncomplete
				}
			}
			if !s.clock().UTC().Before(v.ExpiresAt) {
				v.State = "EXPIRED"
				break
			}
			actual, _, err = s.payments.CreateWithPayerBefore(ctx, payScope(v.Fact.Scope), balanceKey(v), balanceKey(v), v.Method, payment.Money{AmountMinor: v.Fact.Price - v.Fact.Advance, Currency: v.Fact.Currency}, payer, v.ExpiresAt)
			if actual.ID == "" {
				// The provider or acknowledgement may have failed after persistence.
				// Retain the authorization; recovery must query the same command.
				if e := s.save(ctx, tx, &v, now); e != nil {
					return view, e
				}
				if e := tx.Commit(ctx); e != nil {
					return view, e
				}
				return intentView(v, current, nil), ErrPending
			}
			if actual.OrderReference != balanceKey(v) || actual.Method != v.Method || actual.Amount != (payment.Money{AmountMinor: v.Fact.Price - v.Fact.Advance, Currency: v.Fact.Currency}) {
				return view, ErrIncomplete
			}
			v.PaymentID = actual.ID
			found = true
		default:
			v.State = "AUTHORIZED"
		}
	}
	if found {
		// Creation is an order initialization, not a saved-method charge. A row
		// created beyond the customer's deadline cannot become a valid balance.
		superseded := v.State == "CANCELLED" || v.State == "EXPIRED" || v.State == "FAILED" || v.State == "LATE_REFUND_PENDING" || !actual.CreatedAt.Before(v.ExpiresAt)
		refundState := "REFUND_PENDING"
		if superseded {
			refundState = "LATE_REFUND_PENDING"
		}
		var authorized bool
		if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM payment.hosted_initialization_authority WHERE payment_id=$1 AND tenant_id=$2 AND country=$3 AND customer_identity_id=$4 AND expires_at=$5)`, actual.ID, v.Fact.Scope.TenantID, v.Fact.Scope.Country, v.Fact.Scope.CustomerID, v.ExpiresAt).Scan(&authorized); err != nil {
			return view, err
		}
		if !authorized {
			needsReview = true
		}
		fullRefund := actual.RefundAmount != nil && *actual.RefundAmount == actual.Amount
		switch {
		case actual.Status == payment.StatusRefunded:
			if fullRefund {
				v.State = "REFUNDED"
			} else if superseded {
				v.State = "LATE_REFUND_PENDING"
			} else {
				v.State = "REVIEW_REQUIRED"
			}
		case actual.Status == payment.StatusRefundRequested || actual.Status == payment.StatusRefundSubmitted || actual.Status == payment.StatusRefundFailed:
			if fullRefund || superseded {
				v.State = refundState
			} else {
				v.State = "REVIEW_REQUIRED"
			}
		case captured(actual.Status):
			if stop || superseded || v.State == "REFUND_PENDING" || v.State == "CANCEL_PENDING" {
				v.State = refundState
				if effects {
					var updated payment.Payment
					updated, err = s.payments.RequestRefundOnce(ctx, payScope(v.Fact.Scope), actual.ID, actual.Amount, "Service booking balance no longer payable")
					if updated.ID == actual.ID {
						actual = updated
					}
					if err == nil && actual.Status == payment.StatusRefunded {
						v.State = "REFUNDED"
					}
				}
			} else if needsReview {
				v.State = "REVIEW_REQUIRED"
			} else {
				v.State = "SETTLED"
			}
		case actual.Status == payment.StatusCancelled:
			v.State = "CANCELLED"
		case actual.Status == payment.StatusFailedFinal || actual.Status == payment.StatusSignatureInvalid:
			v.State = "FAILED"
		default:
			if stop || superseded {
				v.State = "CANCEL_PENDING"
				if effects {
					var updated payment.Payment
					updated, err = s.payments.CancelUncaptured(payScope(v.Fact.Scope), actual.ID)
					if updated.ID == actual.ID {
						actual = updated
					}
					if err == nil && actual.Status == payment.StatusCancelled {
						v.State = "CANCELLED"
					}
				}
			} else if needsReview {
				v.State = "REVIEW_REQUIRED"
			} else {
				v.State = "PAYMENT_PENDING"
			}
		}
	}
	if e := s.save(ctx, tx, &v, now); e != nil {
		return view, e
	}
	if e := tx.Commit(ctx); e != nil {
		return view, e
	}
	var actualPtr *payment.Payment
	if found {
		actualPtr = &actual
	}
	view = intentView(v, current, actualPtr)
	if (v.State == "EXPIRED" || v.State == "CANCELLED" || v.State == "FAILED") && eligible(current.Status) && sameTerms(v.Fact, current) && depositErr == nil {
		view.AllowedMethods = []payment.Method{method(current.Scope.Country)}
	}
	if err != nil {
		return view, ErrPending
	}
	return view, nil
}
func intentView(v intent, current bookingFact, actual *payment.Payment) View {
	view := baseView(v.Fact)
	view.BookingRevision = current.Revision
	view.IntentID = v.ID
	view.State = v.State
	view.ExpiresAt = &v.ExpiresAt
	view.Payment = actual
	return view
}
func (s *Service) save(ctx context.Context, tx pgx.Tx, v *intent, now time.Time) error {
	var next *time.Time
	switch v.State {
	case "AUTHORIZED", "PAYMENT_PENDING", "CANCEL_PENDING", "REFUND_PENDING", "LATE_REFUND_PENDING":
		n := now.Add(30 * time.Second)
		next = &n
	case "SETTLED", "REVIEW_REQUIRED":
		n := now.Add(15 * time.Minute)
		next = &n
	}
	result, err := tx.Exec(ctx, `UPDATE booking.final_balance_intents SET state=$1,payment_id=NULLIF($2,'')::uuid,next_attempt_at=$3,updated_at=$4 WHERE id=$5 AND tenant_id=$6 AND country=$7 AND customer_identity_id=$8`, v.State, v.PaymentID, next, now, v.ID, v.Fact.Scope.TenantID, v.Fact.Scope.Country, v.Fact.Scope.CustomerID)
	if err == nil && result.RowsAffected() != 1 {
		return ErrConflict
	}
	return err
}
func (s *Service) Recover(ctx context.Context, limit int) (int, error) {
	if ctx == nil || limit < 1 || limit > 100 {
		return 0, ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	rows, err := s.pool.Query(ctx, selectIntent+`WHERE next_attempt_at<=$1 ORDER BY next_attempt_at,id LIMIT $2`, s.clock().UTC(), limit)
	if err != nil {
		return 0, err
	}
	var items []intent
	for rows.Next() {
		v, e := scan(rows)
		if e != nil {
			rows.Close()
			return 0, e
		}
		items = append(items, v)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return 0, err
	}
	count := 0
	var failure error
	for _, v := range items {
		if err := ctx.Err(); err != nil {
			return count, err
		}
		if _, e := s.resume(ctx, v, true); e != nil {
			failure = ErrPending
		} else {
			count++
		}
	}
	return count, failure
}

// ApplyProviderOutcome ignores event-supplied money fields. It re-reads actual
// scoped payment authority, including on late captures for cancelled intents.
func (s *Service) ApplyProviderOutcome(ctx context.Context, p payment.Payment) error {
	if ctx == nil || !validID(p.ID) {
		return ErrInvalid
	}
	rows, err := s.pool.Query(ctx, selectIntent+`WHERE payment_id=$1 OR original_payment_id=$1 ORDER BY created_at,id`, p.ID)
	if err != nil {
		return err
	}
	var items []intent
	for rows.Next() {
		v, e := scan(rows)
		if e != nil {
			rows.Close()
			return e
		}
		items = append(items, v)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, v := range items {
		if _, err = s.resume(ctx, v, true); err != nil {
			return err
		}
	}
	return nil
}
