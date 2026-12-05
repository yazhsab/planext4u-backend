package fulfillment

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/qcommerce"
	"strconv"
	"time"
)

// SeedGovernedQCommerce is an internal service boundary. The authorization is
// an immutable independently approved tariff/OTP record. It never impersonates
// an administrator's current MFA session; the derived actor is a system actor.
func (s *PostgresService) SeedGovernedQCommerce(ctx context.Context, authorizationID string, seed TaskSeed) (DeliveryTask, error) {
	if ctx == nil || !fulfillmentIsUUID(authorizationID) {
		return DeliveryTask{}, ErrInvalidRequest
	}
	var tenant, country string
	e := s.pool.QueryRow(ctx, `SELECT tenant_id::text,country FROM fulfillment.qcommerce_seed_authorizations WHERE id=$1 AND task_id=$2`, authorizationID, seed.ID).Scan(&tenant, &country)
	if e == pgx.ErrNoRows {
		return DeliveryTask{}, ErrForbidden
	}
	if e != nil {
		return DeliveryTask{}, e
	}
	actor := Actor{TenantID: tenant, Country: country, Subject: uuid.NewSHA1(uuid.NameSpaceOID, []byte("qcommerce-system:"+tenant+":"+country)).String(), Roles: []string{"DISPATCH"}, governedAuthorizationID: authorizationID}
	return s.SeedTask(actor, seed)
}

func (s *PostgresService) OfferGovernedQCommerce(ctx context.Context, authorizationID string) (DeliveryTask, bool, error) {
	if ctx == nil || !fulfillmentIsUUID(authorizationID) {
		return DeliveryTask{}, false, ErrInvalidRequest
	}
	var tenant, country, taskID string
	e := s.pool.QueryRow(ctx, `SELECT tenant_id::text,country,task_id::text FROM fulfillment.qcommerce_seed_authorizations WHERE id=$1 AND task_created_at IS NOT NULL`, authorizationID).Scan(&tenant, &country, &taskID)
	if e == pgx.ErrNoRows {
		return DeliveryTask{}, false, ErrForbidden
	}
	if e != nil {
		return DeliveryTask{}, false, e
	}
	value, e := loadPostgresTask(ctx, s.pool, tenant, country, taskID, false)
	if e != nil {
		return value, false, e
	}
	actor := Actor{TenantID: tenant, Country: country, Subject: uuid.NewSHA1(uuid.NameSpaceOID, []byte("qcommerce-system:"+tenant+":"+country)).String(), Roles: []string{"DISPATCH"}, governedAuthorizationID: authorizationID}
	if value.Status == "OFFERED" && value.OfferExpiresAt != nil && !value.OfferExpiresAt.After(s.Now()) {
		// Only an unclaimed, expired offer with this server-owned authorization
		// can be renewed. Assigned and picked-up work stays with its rider.
		value, _, e = s.mutateTask(actor, "qcommerce-expired-offer-"+taskID+"-"+strconv.FormatInt(value.Revision, 10), taskID, value.Revision, "expire-governed-offer", func(ctx context.Context, tx pgx.Tx, task *DeliveryTask, _ fulfillmentPolicy, now time.Time) error {
			if task.Status != "OFFERED" || task.AssignedRiderID != "" || task.OfferExpiresAt == nil || task.OfferExpiresAt.After(now) {
				return ErrConflict
			}
			task.Status, task.OfferExpiresAt = "REASSIGNMENT_REQUIRED", nil
			return insertFulfillmentAudit(ctx, tx, actor, "TASK_OFFER_EXPIRED", "DELIVERY_TASK", task.ID, "Unclaimed governed offer expired before rider acceptance", now)
		})
		if e != nil {
			return value, false, e
		}
	}
	if value.Status == "OFFERED" || value.Status == "ASSIGNED" || value.Status == "PICKED_UP" || value.Status == "DELIVERED" {
		return value, true, nil
	}
	return s.OfferTask(actor, "qcommerce-governed-offer-"+taskID+"-"+strconv.FormatInt(value.Revision, 10), taskID, value.Revision)
}

type governedTaskAuthorization struct {
	ID, Tenant, Country, Customer, Order, Task, Key string
	Seed, Policy, Authority                         json.RawMessage
	Digest, Ciphertext                              []byte
	Expires, Created, CodeCreated                   time.Time
	Earning                                         int64
	Currency                                        string
}

type GovernedOTPVerifier interface {
	DeliveryCodeDigest(key, tenant, country, task, customer string, revision int64, code string) ([]byte, error)
}

// Installed before requests/workers, with the same private runtime keyring as
// the AEAD owner. Database access alone cannot enumerate a six-digit secret.
func (s *PostgresService) SetGovernedOTPVerifier(v GovernedOTPVerifier) { s.governedOTPVerifier = v }

func (s *PostgresService) validateGovernedTaskAuthorization(ctx context.Context, tx pgx.Tx, a Actor, seed TaskSeed, now time.Time) (governedTaskAuthorization, error) {
	var v governedTaskAuthorization
	var policyID string
	var revision int64
	e := tx.QueryRow(ctx, `SELECT id::text,tenant_id::text,country,customer_id::text,order_id::text,task_id::text,key_id,seed_payload,policy_snapshot,source_authority,code_digest,code_ciphertext,otp_expires_at,created_at,otp_created_at,earning_minor,currency,policy_id::text,policy_revision FROM fulfillment.qcommerce_seed_authorizations WHERE id=$1 AND tenant_id=$2 AND country=$3 AND task_id=$4 FOR UPDATE`, a.governedAuthorizationID, a.TenantID, a.Country, seed.ID).Scan(&v.ID, &v.Tenant, &v.Country, &v.Customer, &v.Order, &v.Task, &v.Key, &v.Seed, &v.Policy, &v.Authority, &v.Digest, &v.Ciphertext, &v.Expires, &v.Created, &v.CodeCreated, &v.Earning, &v.Currency, &policyID, &revision)
	if e == pgx.ErrNoRows {
		return v, ErrForbidden
	}
	if e != nil {
		return v, e
	}
	withoutCode := seed
	withoutCode.DeliveryOTP = ""
	expected, _ := json.Marshal(withoutCode)
	var x, y any
	if json.Unmarshal(expected, &x) != nil || json.Unmarshal(v.Seed, &y) != nil {
		return v, ErrForbidden
	}
	actual, _ := json.Marshal(x)
	stored, _ := json.Marshal(y)
	if string(actual) != string(stored) || seed.CustomerID != v.Customer || seed.OrderID != v.Order || seed.Earning.AmountMinor != v.Earning || seed.Earning.Currency != v.Currency || !now.Before(v.Expires) {
		return v, ErrForbidden
	}
	if s.governedOTPVerifier == nil {
		return v, ErrSourceUnavailable
	}
	digest, e := s.governedOTPVerifier.DeliveryCodeDigest(v.Key, v.Tenant, v.Country, v.Task, v.Customer, 1, seed.DeliveryOTP)
	if e != nil {
		return v, ErrSourceUnavailable
	}
	if subtle.ConstantTimeCompare(digest, v.Digest) != 1 {
		return v, ErrForbidden
	}
	var approved bool
	e = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM configuration.qcommerce_dispatch_policy_versions WHERE policy_id=$1 AND revision=$2 AND tenant_id=$3 AND country=$4 AND currency=$5 AND snapshot=$6::jsonb AND requested_by<>approved_by AND created_at<=$7)`, policyID, revision, a.TenantID, a.Country, v.Currency, v.Policy, v.Created).Scan(&approved)
	if e != nil {
		return v, e
	}
	if !approved {
		return v, ErrForbidden
	}
	var p struct {
		ID       string `json:"id"`
		Revision int64  `json:"revision"`
		Currency string `json:"currency"`
		Enabled  bool   `json:"enabled"`
		Base     int64  `json:"base_earning_minor"`
		Rate     int64  `json:"per_km_minor"`
		Maximum  int64  `json:"maximum_earning_minor"`
		TTL      int64  `json:"otp_ttl_seconds"`
	}
	if json.Unmarshal(v.Policy, &p) != nil || p.ID != policyID || p.Revision != revision || p.Currency != v.Currency || !p.Enabled || p.TTL < 300 || p.TTL > 86400 || v.CodeCreated.Before(v.Created) || !v.Expires.Equal(v.CodeCreated.Add(time.Duration(p.TTL)*time.Second)) {
		return v, ErrForbidden
	}
	earning, e := qcommerce.DispatchEarning(p.Base, p.Rate, p.Maximum, int64(seed.DistanceMeters))
	if e != nil || earning != v.Earning {
		return v, ErrForbidden
	}
	return v, nil
}
func (s *PostgresService) createGovernedTaskArtifacts(ctx context.Context, tx pgx.Tx, a Actor, seed TaskSeed, task DeliveryTask, now time.Time) error {
	if a.governedAuthorizationID == "" {
		return nil
	}
	v, e := s.validateGovernedTaskAuthorization(ctx, tx, a, seed, now)
	if e != nil {
		return e
	}
	var proof struct {
		Version     string `json:"version"`
		Tenant      string `json:"tenant_id"`
		Country     string `json:"country"`
		Order       string `json:"order_id"`
		Reservation string `json:"reservation_id"`
		Route       string `json:"route_fingerprint"`
		Earning     int64  `json:"earning_minor"`
		Currency    string `json:"currency"`
	}
	if json.Unmarshal(v.Authority, &proof) != nil || proof.Version != "qcommerce-governed-dispatch-v1" || proof.Tenant != a.TenantID || proof.Country != a.Country || proof.Order != task.OrderID || proof.Earning != seed.Earning.AmountMinor || proof.Currency != seed.Earning.Currency {
		return ErrForbidden
	}
	routing, e := taskRouting(ctx, tx, a.TenantID, a.Country, task.ID)
	if e != nil {
		return e
	}
	if routing == nil || routing.SourceFingerprint != proof.Route || routing.ReservationID != proof.Reservation {
		return ErrForbidden
	}
	if _, e = tx.Exec(ctx, `INSERT INTO fulfillment.qcommerce_task_otps(task_id,authorization_id,tenant_id,country,customer_id,revision,code_digest,code_ciphertext,key_id,expires_at,created_at,updated_at) VALUES($1,$2,$3,$4,$5,1,$6,$7,$8,$9,$10,$10)`, task.ID, v.ID, v.Tenant, v.Country, v.Customer, v.Digest, v.Ciphertext, v.Key, v.Expires, now); e != nil {
		return e
	}
	if _, e = tx.Exec(ctx, `UPDATE fulfillment.qcommerce_seed_authorizations SET task_created_at=$2 WHERE id=$1 AND task_created_at IS NULL`, v.ID, now); e != nil {
		return e
	}
	notice := uuid.NewSHA1(uuid.NameSpaceOID, []byte("qcommerce-customer-otp:"+task.ID+":1")).String()
	_, e = tx.Exec(ctx, `INSERT INTO fulfillment.qcommerce_customer_otp_outbox(id,task_id,otp_revision,tenant_id,country,customer_id,created_at,next_attempt_at) VALUES($1,$2,1,$3,$4,$5,$6,$6) ON CONFLICT(task_id,otp_revision) DO NOTHING`, notice, task.ID, v.Tenant, v.Country, v.Customer, now)
	return e
}

// Failed guesses commit in a separate short transaction before the POD
// transaction starts; returning an error cannot roll the attempt counter back.
func (s *PostgresService) checkGovernedOTPAttempt(ctx context.Context, a Actor, task, code string) error {
	var exists bool
	if e := s.pool.QueryRow(ctx, `SELECT to_regclass('fulfillment.qcommerce_task_otps') IS NOT NULL`).Scan(&exists); e != nil {
		return e
	}
	if !exists {
		return nil
	}
	tx, e := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if e != nil {
		return e
	}
	defer tx.Rollback(ctx)
	var digest []byte
	var expires time.Time
	var attempts int
	var assigned, status string
	var key, customer string
	var revision int64
	e = tx.QueryRow(ctx, `SELECT o.code_digest,o.expires_at,o.failed_attempts,COALESCE(t.assigned_rider_identity_id::text,''),t.status,o.key_id,o.customer_id::text,o.revision FROM fulfillment.qcommerce_task_otps o JOIN fulfillment.delivery_tasks t ON t.id=o.task_id AND t.tenant_id=o.tenant_id AND t.country=o.country WHERE o.tenant_id=$1 AND o.country=$2 AND o.task_id=$3 FOR UPDATE OF o`, a.TenantID, a.Country, task).Scan(&digest, &expires, &attempts, &assigned, &status, &key, &customer, &revision)
	if errors.Is(e, pgx.ErrNoRows) {
		return nil
	}
	if e != nil {
		return e
	}
	if assigned != a.Subject {
		return ErrForbidden
	}
	if status == "DELIVERED" {
		return nil
	}
	if status != "PICKED_UP" {
		return ErrInvalidTransition
	}
	if !s.Now().Before(expires) || attempts >= 5 {
		return ErrOfferExpired
	}
	if s.governedOTPVerifier == nil {
		return ErrSourceUnavailable
	}
	actual, e := s.governedOTPVerifier.DeliveryCodeDigest(key, a.TenantID, a.Country, task, customer, revision, code)
	if e != nil {
		return ErrSourceUnavailable
	}
	if subtle.ConstantTimeCompare(actual, digest) != 1 {
		if _, e = tx.Exec(ctx, `UPDATE fulfillment.qcommerce_task_otps SET failed_attempts=failed_attempts+1,updated_at=$2 WHERE task_id=$1`, task, s.Now()); e != nil {
			return e
		}
		if e = tx.Commit(ctx); e != nil {
			return e
		}
		return ErrForbidden
	}
	return nil
}
func (s *PostgresService) verifyGovernedOTP(ctx context.Context, tx pgx.Tx, a Actor, task, code string, now time.Time) (bool, error) {
	var exists bool
	if e := tx.QueryRow(ctx, `SELECT to_regclass('fulfillment.qcommerce_task_otps') IS NOT NULL`).Scan(&exists); e != nil {
		return false, e
	}
	if !exists {
		return false, nil
	}
	var digest []byte
	var expires time.Time
	var attempts int
	var key, customer string
	var revision int64
	e := tx.QueryRow(ctx, `SELECT code_digest,expires_at,failed_attempts,key_id,customer_id::text,revision FROM fulfillment.qcommerce_task_otps WHERE tenant_id=$1 AND country=$2 AND task_id=$3 FOR SHARE`, a.TenantID, a.Country, task).Scan(&digest, &expires, &attempts, &key, &customer, &revision)
	if e == pgx.ErrNoRows {
		return false, nil
	}
	if e != nil {
		return true, e
	}
	if !now.Before(expires) || attempts >= 5 {
		return true, ErrOfferExpired
	}
	if s.governedOTPVerifier == nil {
		return true, ErrSourceUnavailable
	}
	actual, e := s.governedOTPVerifier.DeliveryCodeDigest(key, a.TenantID, a.Country, task, customer, revision, code)
	if e != nil {
		return true, ErrSourceUnavailable
	}
	if subtle.ConstantTimeCompare(actual, digest) != 1 {
		return true, ErrForbidden
	}
	return true, nil
}
