package qcommercedispatch

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/fulfillment"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"github.com/yazhsab/planext4u-backend/internal/qcommerce"
)

type readyJob struct {
	ID, Tenant, Country, Customer, Order, Shipment, Currency, State, Authorization, Token string
	Attempts                                                                              int
}
type seedAuthorization struct {
	ID, Task, Tenant, Country, Customer, Order, Key string
	Seed                                            fulfillment.TaskSeed
	Policy                                          Policy
	Cipher                                          []byte
	CodeCreated, Expires                            time.Time
	TaskCreated                                     *time.Time
}

func (s *Service) claim(ctx context.Context) (readyJob, bool, error) {
	now, token := s.clock().UTC(), uuid.NewString()
	var j readyJob
	e := s.pool.QueryRow(ctx, `WITH due AS(SELECT id FROM ordering.qcommerce_ready_dispatches WHERE state IN('PENDING','SETUP_UNAVAILABLE','AUTHORIZED') AND next_attempt_at<=$1 AND (lease_until IS NULL OR lease_until<=$1) ORDER BY next_attempt_at,id LIMIT 1 FOR UPDATE SKIP LOCKED) UPDATE ordering.qcommerce_ready_dispatches j SET lease_token=$2,lease_until=$3,attempts=j.attempts+1,updated_at=$1 FROM due WHERE j.id=due.id RETURNING j.id::text,j.tenant_id::text,j.country,j.customer_id::text,j.order_id::text,COALESCE(j.shipment_id::text,''),j.currency,j.state,COALESCE(j.authorization_id::text,''),j.lease_token::text,j.attempts`, now, token, now.Add(time.Minute)).Scan(&j.ID, &j.Tenant, &j.Country, &j.Customer, &j.Order, &j.Shipment, &j.Currency, &j.State, &j.Authorization, &j.Token, &j.Attempts)
	if e == pgx.ErrNoRows {
		return j, false, nil
	}
	return j, e == nil, e
}
func (s *Service) saveJob(ctx context.Context, j readyJob, state, reason, task string) error {
	var next any
	if state == "PENDING" || state == "SETUP_UNAVAILABLE" || state == "AUTHORIZED" {
		next = s.clock().UTC().Add(5 * time.Second)
	}
	r, e := s.pool.Exec(ctx, `UPDATE ordering.qcommerce_ready_dispatches SET state=$1,setup_reason=NULLIF($2,''),next_attempt_at=$3,task_id=COALESCE(NULLIF($4,'')::uuid,task_id),lease_token=NULL,lease_until=NULL,updated_at=$5 WHERE id=$6 AND lease_token=$7`, state, reason, next, task, s.clock().UTC(), j.ID, j.Token)
	if e != nil {
		return e
	}
	if r.RowsAffected() != 1 {
		return ErrConflict
	}
	return nil
}
func (s *Service) loadAuthorization(ctx context.Context, id string) (seedAuthorization, error) {
	var a seedAuthorization
	var seed, policy []byte
	e := s.pool.QueryRow(ctx, `SELECT id::text,task_id::text,tenant_id::text,country,customer_id::text,order_id::text,key_id,seed_payload,policy_snapshot,code_ciphertext,otp_created_at,otp_expires_at,task_created_at FROM fulfillment.qcommerce_seed_authorizations WHERE id=$1`, id).Scan(&a.ID, &a.Task, &a.Tenant, &a.Country, &a.Customer, &a.Order, &a.Key, &seed, &policy, &a.Cipher, &a.CodeCreated, &a.Expires, &a.TaskCreated)
	if e == pgx.ErrNoRows {
		return a, ErrNotFound
	}
	if e != nil {
		return a, e
	}
	if json.Unmarshal(seed, &a.Seed) != nil || json.Unmarshal(policy, &a.Policy) != nil || !policyValid(a.Policy) {
		return a, ErrConflict
	}
	return a, nil
}
func (s *Service) authorize(ctx context.Context, j readyJob) (seedAuthorization, error) {
	p, e := loadPolicy(ctx, s.pool, j.Tenant, j.Country, j.Currency)
	if e != nil {
		return seedAuthorization{}, e
	}
	var snapshot []byte
	e = s.pool.QueryRow(ctx, `SELECT checkout_snapshot FROM ordering.qcommerce_dispatch_orders WHERE id=$1 AND tenant_id=$2 AND country=$3 AND customer_identity_id=$4`, j.Order, j.Tenant, j.Country, j.Customer).Scan(&snapshot)
	if e == pgx.ErrNoRows {
		return seedAuthorization{}, ErrNotFound
	}
	if e != nil {
		return seedAuthorization{}, e
	}
	var original order.CheckoutSnapshot
	if json.Unmarshal(snapshot, &original) != nil || original.FulfillmentMode != "Q_COMMERCE" || original.QCommerceRoute == nil || original.Total.Currency != j.Currency {
		return seedAuthorization{}, ErrConflict
	}
	earning, e := qcommerce.DispatchEarning(p.BaseEarningMinor, p.PerKMMinor, p.MaximumEarningMinor, original.QCommerceRoute.DistanceMeters)
	if e != nil {
		return seedAuthorization{}, e
	}
	code, e := randomCode()
	if e != nil {
		return seedAuthorization{}, e
	}
	seed, e := s.bridge.BuildAutomatedQCommerceSeed(ctx, j.Tenant, j.Country, j.Customer, j.Order, j.Shipment, fulfillment.Money{AmountMinor: earning, Currency: j.Currency}, code)
	if e != nil {
		return seedAuthorization{}, e
	}
	sealed, e := s.seal(j.Tenant, j.Country, seed.ID, j.Customer, code, 1)
	if e != nil {
		return seedAuthorization{}, e
	}
	tx, e := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if e != nil {
		return seedAuthorization{}, e
	}
	defer tx.Rollback(ctx)
	if e = policyLock(ctx, tx, j.Tenant, j.Country, j.Currency, false); e != nil {
		return seedAuthorization{}, e
	}
	latest, e := loadPolicy(ctx, tx, j.Tenant, j.Country, j.Currency)
	if e != nil {
		return seedAuthorization{}, e
	}
	if hash(latest) != hash(p) {
		return seedAuthorization{}, ErrConflict
	}
	if _, e = tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended($1,0))`, "qcommerce-order:"+j.Tenant+":"+j.Country+":"+j.Order); e != nil {
		return seedAuthorization{}, e
	}
	var lease bool
	e = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM ordering.qcommerce_ready_dispatches WHERE id=$1 AND lease_token=$2 AND lease_until>$3 AND authorization_id IS NULL)`, j.ID, j.Token, s.clock().UTC()).Scan(&lease)
	if e != nil {
		return seedAuthorization{}, e
	}
	if !lease {
		return seedAuthorization{}, ErrConflict
	}
	var current []byte
	e = tx.QueryRow(ctx, `SELECT checkout_snapshot FROM ordering.qcommerce_dispatch_orders WHERE id=$1 AND tenant_id=$2 AND country=$3 AND customer_identity_id=$4`, j.Order, j.Tenant, j.Country, j.Customer).Scan(&current)
	if e != nil {
		return seedAuthorization{}, e
	}
	var fresh order.CheckoutSnapshot
	if json.Unmarshal(current, &fresh) != nil || hash(fresh) != hash(original) {
		return seedAuthorization{}, ErrConflict
	}
	now := s.clock().UTC().Truncate(time.Microsecond)
	id := uuid.NewSHA1(uuid.NameSpaceOID, []byte("qcommerce-authorization:"+j.ID)).String()
	seed.DeliveryOTP = ""
	seedPayload, _ := json.Marshal(seed)
	policyPayload, _ := json.Marshal(p)
	digest, e := s.DeliveryCodeDigest(s.currentKey, j.Tenant, j.Country, seed.ID, j.Customer, 1, code)
	if e != nil {
		return seedAuthorization{}, e
	}
	authority := map[string]any{"version": "qcommerce-governed-dispatch-v1", "tenant_id": j.Tenant, "country": j.Country, "order_id": j.Order, "shipment_id": j.Shipment, "reservation_id": original.ReservationID, "route_fingerprint": original.QCommerceRoute.Fingerprint, "original_order_fingerprint": hash(original), "original_payment_id": original.PaymentID, "checkout_reference": original.CheckoutReference, "policy_id": p.ID, "policy_revision": p.Revision, "policy": p, "distance_meters": original.QCommerceRoute.DistanceMeters, "earning_minor": earning, "currency": j.Currency, "authorized_at": now}
	proof, _ := json.Marshal(authority)
	expires := now.Add(time.Duration(p.OTPTTLSeconds) * time.Second)
	_, e = tx.Exec(ctx, `INSERT INTO fulfillment.qcommerce_seed_authorizations(id,job_id,task_id,tenant_id,country,customer_id,order_id,shipment_id,policy_id,policy_revision,earning_minor,currency,policy_snapshot,seed_payload,source_authority,code_digest,code_ciphertext,key_id,otp_created_at,otp_expires_at,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,NULLIF($8,'')::uuid,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$19)`, id, j.ID, seed.ID, j.Tenant, j.Country, j.Customer, j.Order, j.Shipment, p.ID, p.Revision, earning, j.Currency, policyPayload, seedPayload, proof, digest, sealed, s.currentKey, now, expires)
	if e != nil {
		return seedAuthorization{}, e
	}
	result, e := tx.Exec(ctx, `UPDATE ordering.qcommerce_ready_dispatches SET authorization_id=$1,state='AUTHORIZED',setup_reason=NULL,updated_at=$2 WHERE id=$3 AND lease_token=$4 AND lease_until>$2`, id, now, j.ID, j.Token)
	if e != nil {
		return seedAuthorization{}, e
	}
	if result.RowsAffected() != 1 {
		return seedAuthorization{}, ErrConflict
	}
	if e = tx.Commit(ctx); e != nil {
		return seedAuthorization{}, e
	}
	return s.loadAuthorization(ctx, id)
}
func (s *Service) renewUncreated(ctx context.Context, a seedAuthorization) (seedAuthorization, error) {
	if a.TaskCreated != nil || s.clock().UTC().Before(a.Expires) {
		return a, nil
	}
	code, e := randomCode()
	if e != nil {
		return a, e
	}
	sealed, e := s.seal(a.Tenant, a.Country, a.Task, a.Customer, code, 1)
	if e != nil {
		return a, e
	}
	now := s.clock().UTC().Truncate(time.Microsecond)
	digest, e := s.DeliveryCodeDigest(s.currentKey, a.Tenant, a.Country, a.Task, a.Customer, 1, code)
	if e != nil {
		return a, e
	}
	r, e := s.pool.Exec(ctx, `UPDATE fulfillment.qcommerce_seed_authorizations SET code_digest=$2,code_ciphertext=$3,key_id=$4,otp_created_at=$5,otp_expires_at=$6 WHERE id=$1 AND task_created_at IS NULL AND otp_expires_at<=$5`, a.ID, digest, sealed, s.currentKey, now, now.Add(time.Duration(a.Policy.OTPTTLSeconds)*time.Second))
	if e != nil {
		return a, e
	}
	if r.RowsAffected() != 1 {
		return s.loadAuthorization(ctx, a.ID)
	}
	return s.loadAuthorization(ctx, a.ID)
}

// ProcessReady never seeds a task without explicit tariff, cryptographic key,
// customer delivery channel and trusted runtime source adapters.
func (s *Service) ProcessReady(ctx context.Context, limit int) (int, error) {
	if ctx == nil || limit < 1 || limit > 100 {
		return 0, ErrInvalid
	}
	processed := 0
	for i := 0; i < limit; i++ {
		j, found, e := s.claim(ctx)
		if e != nil {
			return processed, e
		}
		if !found {
			break
		}
		reason := ""
		if s.tasks == nil || s.bridge == nil {
			reason = "WORKER_UNAVAILABLE"
		} else if s.sink == nil {
			reason = "CUSTOMER_CHANNEL_UNAVAILABLE"
		} else if j.Authorization == "" && s.ciphers[s.currentKey] == nil {
			reason = "OTP_KEY_UNAVAILABLE"
		}
		if reason == "" {
			if check, ok := s.sink.(CustomerChannelReadiness); ok {
				if x := check.QCommerceChannelAvailable(ctx, j.Tenant, j.Country); x != nil {
					reason = "CUSTOMER_CHANNEL_UNAVAILABLE"
				}
			}
		}
		if reason != "" {
			if e = s.saveJob(ctx, j, "SETUP_UNAVAILABLE", reason, ""); e != nil {
				return processed, e
			}
			continue
		}
		var a seedAuthorization
		if j.Authorization == "" {
			a, e = s.authorize(ctx, j)
		} else {
			a, e = s.loadAuthorization(ctx, j.Authorization)
		}
		if e != nil {
			state, reason := "PENDING", "SOURCE_RETRY_PENDING"
			switch {
			case errors.Is(e, ErrUnavailable):
				state, reason = "SETUP_UNAVAILABLE", "ACTIVE_POLICY_UNAVAILABLE"
			case errors.Is(e, fulfillment.ErrSourceUnavailable):
				state, reason = "SETUP_UNAVAILABLE", "SOURCE_SETUP_UNAVAILABLE"
			case errors.Is(e, ErrNotFound), errors.Is(e, fulfillment.ErrInvalidTransition), errors.Is(e, order.ErrOrderNotFound):
				state, reason = "CANCELLED", "SOURCE_NO_LONGER_READY"
			case errors.Is(e, ErrConflict), errors.Is(e, qcommerce.ErrConflict):
				state, reason = "REQUIRES_REVIEW", "SOURCE_AUTHORITY_CHANGED"
			}
			if x := s.saveJob(ctx, j, state, reason, ""); x != nil {
				return processed, x
			}
			continue
		}
		if a.TaskCreated == nil {
			a, e = s.renewUncreated(ctx, a)
			if e == nil {
				var code string
				code, e = s.open(a.Key, a.Tenant, a.Country, a.Task, a.Customer, 1, a.Cipher)
				if e == nil {
					a.Seed.DeliveryOTP = code
					_, e = s.tasks.SeedGovernedQCommerce(ctx, a.ID, a.Seed)
				}
			}
			if e != nil {
				state, reason := "AUTHORIZED", "TASK_CREATION_RETRY_PENDING"
				if errors.Is(e, ErrUnavailable) {
					state, reason = "SETUP_UNAVAILABLE", "OTP_KEY_UNAVAILABLE"
				}
				if errors.Is(e, fulfillment.ErrForbidden) || errors.Is(e, fulfillment.ErrConflict) {
					state, reason = "REQUIRES_REVIEW", "TASK_AUTHORIZATION_REJECTED"
				}
				if errors.Is(e, fulfillment.ErrInvalidTransition) {
					state, reason = "CANCELLED", "SOURCE_NO_LONGER_READY"
				}
				if x := s.saveJob(ctx, j, state, reason, ""); x != nil {
					return processed, x
				}
				continue
			}
			fresh, x := s.loadAuthorization(ctx, a.ID)
			if x != nil {
				return processed, x
			}
			if fresh.TaskCreated == nil {
				if e = s.saveJob(ctx, j, "REQUIRES_REVIEW", "UNAUTHORIZED_EXISTING_TASK", a.Task); e != nil {
					return processed, e
				}
				continue
			}
		}
		if e = s.saveJob(ctx, j, "CREATED", "", a.Task); e != nil {
			return processed, e
		}
		processed++
	}
	return processed, nil
}

func (s *Service) ProcessOffers(ctx context.Context, limit int) (int, error) {
	if ctx == nil || limit < 1 || limit > 100 {
		return 0, ErrInvalid
	}
	if s.tasks == nil {
		return 0, ErrUnavailable
	}
	rows, e := s.pool.Query(ctx, `SELECT a.id::text,a.tenant_id::text,a.country,a.customer_id::text,a.task_id::text,o.revision,o.expires_at FROM fulfillment.qcommerce_seed_authorizations a JOIN fulfillment.delivery_tasks t ON t.id=a.task_id AND t.tenant_id=a.tenant_id AND t.country=a.country JOIN fulfillment.qcommerce_task_otps o ON o.task_id=t.id WHERE a.task_created_at IS NOT NULL AND (t.status IN('READY_FOR_DISPATCH','REASSIGNMENT_REQUIRED') OR (t.status='OFFERED' AND t.offer_expires_at<=$2 AND t.assigned_rider_identity_id IS NULL)) ORDER BY a.created_at,a.id LIMIT $1`, limit, s.clock().UTC())
	if e != nil {
		return 0, e
	}
	type candidate struct {
		id, tenant, country, customer, task string
		revision                            int64
		expires                             time.Time
	}
	ids := []candidate{}
	for rows.Next() {
		var id candidate
		if e = rows.Scan(&id.id, &id.tenant, &id.country, &id.customer, &id.task, &id.revision, &id.expires); e != nil {
			rows.Close()
			return 0, e
		}
		ids = append(ids, id)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return 0, e
	}
	count := 0
	for _, id := range ids {
		if s.sink == nil || s.ciphers[s.currentKey] == nil {
			continue
		}
		if check, ok := s.sink.(CustomerChannelReadiness); ok {
			if e = check.QCommerceChannelAvailable(ctx, id.tenant, id.country); e != nil {
				continue
			}
		}
		if !s.clock().UTC().Before(id.expires) {
			_, _, e = s.ReissueOTP(ctx, CustomerScope{id.tenant, id.country, id.customer}, id.task, "qcommerce-auto-renew-"+id.task+"-"+fmtRevision(id.revision), id.revision)
			if errors.Is(e, ErrConflict) || errors.Is(e, ErrNotFound) || errors.Is(e, ErrForbidden) {
				continue
			}
			if e != nil {
				return count, e
			}
		}
		if _, _, e = s.tasks.OfferGovernedQCommerce(ctx, id.id); e != nil {
			if errors.Is(e, fulfillment.ErrSourceUnavailable) || errors.Is(e, fulfillment.ErrConflict) {
				continue
			}
			return count, e
		}
		count++
	}
	return count, nil
}
