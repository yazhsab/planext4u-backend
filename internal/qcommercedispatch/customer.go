package qcommercedispatch

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"regexp"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type taskOTP struct {
	Tenant, Country, Customer, Task, Order, Key, Status, Authorization string
	Revision                                                           int64
	Cipher, Digest                                                     []byte
	Expires                                                            time.Time
	Attempts                                                           int
	Policy                                                             Policy
}

func customerScopeValid(s CustomerScope) bool {
	return scope(s.TenantID, s.Country) && id(s.CustomerID)
}
func activeCustomer(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, s CustomerScope) error {
	var active bool
	e := q.QueryRow(ctx, `SELECT identity.participant_is_operational($1,$2,$3)`, s.TenantID, s.Country, s.CustomerID).Scan(&active)
	if e != nil {
		return e
	}
	if !active {
		return ErrForbidden
	}
	return nil
}
func loadTaskOTP(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, s CustomerScope, task string) (taskOTP, error) {
	var o taskOTP
	var policy []byte
	e := q.QueryRow(ctx, `SELECT o.tenant_id::text,o.country,o.customer_id::text,o.task_id::text,t.order_id::text,o.key_id,t.status,o.authorization_id::text,o.revision,o.code_ciphertext,o.code_digest,o.expires_at,o.failed_attempts,a.policy_snapshot FROM fulfillment.qcommerce_task_otps o JOIN fulfillment.delivery_tasks t ON t.id=o.task_id AND t.tenant_id=o.tenant_id AND t.country=o.country JOIN fulfillment.qcommerce_seed_authorizations a ON a.id=o.authorization_id WHERE o.tenant_id=$1 AND o.country=$2 AND o.customer_id=$3 AND o.task_id=$4`, s.TenantID, s.Country, s.CustomerID, task).Scan(&o.Tenant, &o.Country, &o.Customer, &o.Task, &o.Order, &o.Key, &o.Status, &o.Authorization, &o.Revision, &o.Cipher, &o.Digest, &o.Expires, &o.Attempts, &policy)
	if e == pgx.ErrNoRows {
		return o, ErrNotFound
	}
	if e != nil {
		return o, e
	}
	if json.Unmarshal(policy, &o.Policy) != nil || !policyValid(o.Policy) {
		return o, ErrConflict
	}
	return o, nil
}
func liveTaskStatus(v string) bool {
	return v == "READY_FOR_DISPATCH" || v == "OFFERED" || v == "REASSIGNMENT_REQUIRED" || v == "ASSIGNED" || v == "PICKED_UP"
}

// CustomerOTP is called only with the authenticated CUSTOMER principal's own
// scope. The HTTP handler never accepts a customer identifier from request JSON.
func (s *Service) CustomerOTP(ctx context.Context, scope CustomerScope, taskID string) (Code, error) {
	if ctx == nil || !customerScopeValid(scope) || !id(taskID) {
		return Code{}, ErrForbidden
	}
	if e := activeCustomer(ctx, s.pool, scope); e != nil {
		return Code{}, e
	}
	o, e := loadTaskOTP(ctx, s.pool, scope, taskID)
	if e != nil {
		return Code{}, e
	}
	if !liveTaskStatus(o.Status) {
		return Code{}, ErrNotFound
	}
	if !s.clock().UTC().Before(o.Expires) || o.Attempts >= 5 {
		return Code{}, ErrCodeExpired
	}
	plain, e := s.open(o.Key, o.Tenant, o.Country, o.Task, o.Customer, o.Revision, o.Cipher)
	if e != nil {
		return Code{}, e
	}
	h, e := s.DeliveryCodeDigest(o.Key, o.Tenant, o.Country, o.Task, o.Customer, o.Revision, plain)
	if e != nil {
		return Code{}, e
	}
	if subtle.ConstantTimeCompare(h, o.Digest) != 1 {
		return Code{}, ErrConflict
	}
	return Code{State: "READY", Revision: o.Revision, TaskID: o.Task, OrderID: o.Order, Code: plain, ExpiresAt: o.Expires}, nil
}
func (s *Service) ReissueOTP(ctx context.Context, scope CustomerScope, taskID, key string, expectedRevision int64) (CodeStatus, bool, error) {
	if ctx == nil || !customerScopeValid(scope) || !id(taskID) || !regexp.MustCompile(`^[A-Za-z0-9._:-]{16,128}$`).MatchString(key) || expectedRevision < 1 {
		return CodeStatus{}, false, ErrInvalid
	}
	if s.ciphers[s.currentKey] == nil {
		return CodeStatus{}, false, ErrUnavailable
	}
	tx, e := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if e != nil {
		return CodeStatus{}, false, e
	}
	defer tx.Rollback(ctx)
	if _, e = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "qcommerce-otp:"+scope.TenantID+":"+scope.Country+":"+taskID); e != nil {
		return CodeStatus{}, false, e
	}
	if e = activeCustomer(ctx, tx, scope); e != nil {
		return CodeStatus{}, false, e
	}
	var previous CodeStatus
	var oldExpected int64
	e = tx.QueryRow(ctx, `SELECT task_id::text,otp_revision,expires_at,expected_revision FROM fulfillment.qcommerce_otp_reissues WHERE tenant_id=$1 AND country=$2 AND customer_id=$3 AND task_id=$4 AND idempotency_key=$5`, scope.TenantID, scope.Country, scope.CustomerID, taskID, key).Scan(&previous.TaskID, &previous.Revision, &previous.ExpiresAt, &oldExpected)
	if e == nil {
		if oldExpected != expectedRevision {
			return previous, false, ErrConflict
		}
		return previous, true, nil
	}
	if e != pgx.ErrNoRows {
		return previous, false, e
	}
	// Match task->OTP lock order used by delivery completion. A code rotation
	// cannot race a successful POD transaction or become valid after delivery.
	var ignored string
	e = tx.QueryRow(ctx, `SELECT id::text FROM fulfillment.delivery_tasks WHERE tenant_id=$1 AND country=$2 AND id=$3 FOR UPDATE`, scope.TenantID, scope.Country, taskID).Scan(&ignored)
	if e == pgx.ErrNoRows {
		return CodeStatus{}, false, ErrNotFound
	}
	if e != nil {
		return CodeStatus{}, false, e
	}
	o, e := loadTaskOTP(ctx, tx, scope, taskID)
	if e != nil {
		return CodeStatus{}, false, e
	}
	if !liveTaskStatus(o.Status) {
		return CodeStatus{}, false, ErrNotFound
	}
	if o.Revision != expectedRevision {
		return CodeStatus{}, false, ErrConflict
	}
	oldPlain, e := s.open(o.Key, o.Tenant, o.Country, o.Task, o.Customer, o.Revision, o.Cipher)
	if e != nil {
		return CodeStatus{}, false, e
	}
	plain, e := randomDifferentCode(oldPlain)
	if e != nil {
		return CodeStatus{}, false, e
	}
	revision := o.Revision + 1
	sealed, e := s.seal(o.Tenant, o.Country, o.Task, o.Customer, plain, revision)
	if e != nil {
		return CodeStatus{}, false, e
	}
	now := s.clock().UTC().Truncate(time.Microsecond)
	expires := now.Add(time.Duration(o.Policy.OTPTTLSeconds) * time.Second)
	digest, e := s.DeliveryCodeDigest(s.currentKey, o.Tenant, o.Country, o.Task, o.Customer, revision, plain)
	if e != nil {
		return CodeStatus{}, false, e
	}
	_, e = tx.Exec(ctx, `UPDATE fulfillment.qcommerce_task_otps SET revision=$2,code_digest=$3,code_ciphertext=$4,key_id=$5,expires_at=$6,failed_attempts=0,updated_at=$7 WHERE task_id=$1 AND revision=$8`, taskID, revision, digest, sealed, s.currentKey, expires, now, expectedRevision)
	if e != nil {
		return CodeStatus{}, false, e
	}
	if _, e = tx.Exec(ctx, `UPDATE fulfillment.delivery_tasks SET delivery_otp_digest=$2 WHERE id=$1`, taskID, digest); e != nil {
		return CodeStatus{}, false, e
	}
	notice := uuid.NewSHA1(uuid.NameSpaceOID, []byte("qcommerce-customer-otp:"+taskID+":"+fmtRevision(revision))).String()
	if _, e = tx.Exec(ctx, `INSERT INTO fulfillment.qcommerce_customer_otp_outbox(id,task_id,otp_revision,tenant_id,country,customer_id,created_at,next_attempt_at) VALUES($1,$2,$3,$4,$5,$6,$7,$7)`, notice, taskID, revision, o.Tenant, o.Country, o.Customer, now); e != nil {
		return CodeStatus{}, false, e
	}
	if _, e = tx.Exec(ctx, `INSERT INTO fulfillment.qcommerce_otp_reissues(tenant_id,country,customer_id,task_id,idempotency_key,expected_revision,otp_revision,expires_at,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, o.Tenant, o.Country, o.Customer, taskID, key, expectedRevision, revision, expires, now); e != nil {
		return CodeStatus{}, false, e
	}
	return CodeStatus{TaskID: taskID, Revision: revision, ExpiresAt: expires}, false, tx.Commit(ctx)
}
func fmtRevision(v int64) string { return strconv.FormatInt(v, 10) }
