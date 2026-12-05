package qcommercedispatch

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/deliverysync"
	"github.com/yazhsab/planext4u-backend/internal/financial"
	"github.com/yazhsab/planext4u-backend/internal/fulfillment"
)

type Service struct {
	pool             *pgxpool.Pool
	clock            func() time.Time
	ciphers          map[string]cipher.AEAD
	verificationKeys map[string][]byte
	currentKey       string
	sink             CustomerOTPSink
	tasks            *fulfillment.PostgresService
	bridge           *deliverysync.Service
}

func NewService(pool *pgxpool.Pool, clock func() time.Time, options Options) (*Service, error) {
	if pool == nil || clock == nil || len(options.Keys) > 8 {
		return nil, ErrInvalid
	}
	s := &Service{pool: pool, clock: clock, ciphers: map[string]cipher.AEAD{}, verificationKeys: map[string][]byte{}, currentKey: options.CurrentKeyID, sink: options.CustomerSink}
	for key, value := range options.Keys {
		if !regexp.MustCompile(`^[A-Za-z0-9._:-]{8,64}$`).MatchString(key) || len(value) != 32 {
			return nil, ErrInvalid
		}
		block, e := aes.NewCipher(append([]byte{}, value...))
		if e != nil {
			return nil, e
		}
		a, e := cipher.NewGCM(block)
		if e != nil {
			return nil, e
		}
		s.ciphers[key] = a
		derived := hmac.New(sha256.New, value)
		derived.Write([]byte("planext4u-qcommerce-otp-verification-v1"))
		s.verificationKeys[key] = derived.Sum(nil)
	}
	if s.currentKey != "" && !regexp.MustCompile(`^[A-Za-z0-9._:-]{8,64}$`).MatchString(s.currentKey) {
		return nil, ErrInvalid
	}
	return s, nil
}

// SetRuntime is installed before serving requests or starting workers. An admin
// policy-only process may omit runtime dependencies and never call workers.
func (s *Service) SetRuntime(tasks *fulfillment.PostgresService, bridge *deliverysync.Service) error {
	if tasks == nil || bridge == nil {
		return ErrInvalid
	}
	s.tasks = tasks
	s.bridge = bridge
	if len(s.verificationKeys) > 0 {
		tasks.SetGovernedOTPVerifier(s)
	}
	return nil
}
func (s *Service) Ready(ctx context.Context) error {
	var ok bool
	e := s.pool.QueryRow(ctx, `SELECT to_regclass('configuration.qcommerce_dispatch_policy_versions') IS NOT NULL AND to_regclass('ordering.qcommerce_ready_dispatches') IS NOT NULL AND to_regclass('fulfillment.qcommerce_seed_authorizations') IS NOT NULL AND to_regclass('fulfillment.qcommerce_task_otps') IS NOT NULL AND to_regclass('fulfillment.qcommerce_customer_otp_outbox') IS NOT NULL`).Scan(&ok)
	if e != nil {
		return e
	}
	if !ok {
		return ErrUnavailable
	}
	return nil
}
func id(v string) bool       { u, e := uuid.Parse(v); return e == nil && u != uuid.Nil && u.String() == v }
func scope(t, c string) bool { return id(t) && regexp.MustCompile(`^[A-Z]{2}$`).MatchString(c) }
func decode(b []byte, out any) bool {
	if len(b) > 65536 {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	return d.Decode(out) == nil && d.Decode(new(any)) == io.EOF
}
func hash(v any) string {
	b, _ := json.Marshal(v)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}
func dbError(e error) error {
	var p *pgconn.PgError
	if errors.As(e, &p) {
		switch p.Code {
		case "23505", "23503":
			return ErrConflict
		case "23514", "22003", "22001":
			return ErrInvalid
		}
	}
	return e
}
func policyLock(ctx context.Context, tx pgx.Tx, t, c, currency string, write bool) error {
	f := `SELECT pg_advisory_xact_lock_shared(hashtextextended($1,0))`
	if write {
		f = `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`
	}
	_, e := tx.Exec(ctx, f, "qcommerce-dispatch-policy:"+t+":"+c+":"+currency)
	return e
}
func policyValid(p Policy) bool {
	return id(p.ID) && p.Revision > 0 && regexp.MustCompile(`^[A-Z]{3}$`).MatchString(p.Currency) && p.BaseEarningMinor >= 0 && p.BaseEarningMinor <= financial.MaxSafeMinor && p.PerKMMinor >= 0 && p.PerKMMinor <= financial.MaxSafeMinor && p.MaximumEarningMinor > 0 && p.MaximumEarningMinor <= financial.MaxSafeMinor && p.BaseEarningMinor <= p.MaximumEarningMinor && (p.BaseEarningMinor > 0 || p.PerKMMinor > 0) && p.OTPTTLSeconds >= 300 && p.OTPTTLSeconds <= 86400
}
func (s *Service) Apply(ctx context.Context, a Authorization, action, target string, raw []byte) error {
	a.Reason = strings.TrimSpace(a.Reason)
	if ctx == nil || !scope(a.TenantID, a.Country) || !id(a.RequestedBy) || !id(a.ApprovedBy) || a.RequestedBy == a.ApprovedBy || utf8.RuneCountInString(a.Reason) < 8 || utf8.RuneCountInString(a.Reason) > 500 || !regexp.MustCompile(`^[A-Za-z0-9._:-]{8,160}$`).MatchString(a.ChangeID) {
		return ErrForbidden
	}
	if action != SetPolicy || !id(target) {
		return ErrInvalid
	}
	var in PolicyInput
	if !decode(raw, &in) || in.ExpectedRevision < 0 {
		return ErrInvalid
	}
	p := Policy{ID: target, Revision: in.ExpectedRevision + 1, Currency: in.Currency, Enabled: in.Enabled, BaseEarningMinor: in.BaseEarningMinor, PerKMMinor: in.PerKMMinor, MaximumEarningMinor: in.MaximumEarningMinor, OTPTTLSeconds: in.OTPTTLSeconds}
	if !policyValid(p) {
		return ErrInvalid
	}
	fp := hash(struct {
		A              Authorization
		Action, Target string
		Input          PolicyInput
	}{a, action, target, in})
	tx, e := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if e != nil {
		return e
	}
	defer tx.Rollback(ctx)
	if e = policyLock(ctx, tx, a.TenantID, a.Country, p.Currency, true); e != nil {
		return e
	}
	var old string
	e = tx.QueryRow(ctx, `SELECT fingerprint FROM configuration.qcommerce_dispatch_policy_commands WHERE change_id=$1`, a.ChangeID).Scan(&old)
	if e == nil {
		if old != fp {
			return ErrConflict
		}
		return nil
	}
	if e != pgx.ErrNoRows {
		return e
	}
	var currentID string
	var revision int64
	e = tx.QueryRow(ctx, `SELECT id::text,revision FROM configuration.qcommerce_dispatch_policies WHERE tenant_id=$1 AND country=$2 AND currency=$3`, a.TenantID, a.Country, p.Currency).Scan(&currentID, &revision)
	if e != nil && e != pgx.ErrNoRows {
		return e
	}
	if revision != in.ExpectedRevision || revision > 0 && currentID != target {
		return ErrConflict
	}
	b, _ := json.Marshal(p)
	now := s.clock().UTC().Truncate(time.Microsecond)
	r, e := tx.Exec(ctx, `INSERT INTO configuration.qcommerce_dispatch_policies(id,tenant_id,country,currency,revision,enabled,snapshot) VALUES($1,$2,$3,$4,$5,$6,$7) ON CONFLICT(id) DO UPDATE SET revision=EXCLUDED.revision,enabled=EXCLUDED.enabled,snapshot=EXCLUDED.snapshot WHERE qcommerce_dispatch_policies.tenant_id=EXCLUDED.tenant_id AND qcommerce_dispatch_policies.country=EXCLUDED.country AND qcommerce_dispatch_policies.currency=EXCLUDED.currency`, target, a.TenantID, a.Country, p.Currency, p.Revision, p.Enabled, b)
	if e != nil {
		return dbError(e)
	}
	if r.RowsAffected() != 1 {
		return ErrConflict
	}
	if _, e = tx.Exec(ctx, `INSERT INTO configuration.qcommerce_dispatch_policy_versions(policy_id,tenant_id,country,currency,revision,snapshot,change_id,requested_by,approved_by,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, target, a.TenantID, a.Country, p.Currency, p.Revision, b, a.ChangeID, a.RequestedBy, a.ApprovedBy, now); e != nil {
		return dbError(e)
	}
	if _, e = tx.Exec(ctx, `INSERT INTO configuration.qcommerce_dispatch_policy_commands(change_id,tenant_id,country,requested_by,approved_by,policy_id,fingerprint,reason,payload,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, a.ChangeID, a.TenantID, a.Country, a.RequestedBy, a.ApprovedBy, target, fp, a.Reason, raw, now); e != nil {
		return dbError(e)
	}
	return dbError(tx.Commit(ctx))
}
func loadPolicy(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, t, c, currency string) (Policy, error) {
	var b []byte
	e := q.QueryRow(ctx, `SELECT snapshot FROM configuration.qcommerce_dispatch_policies WHERE tenant_id=$1 AND country=$2 AND currency=$3`, t, c, currency).Scan(&b)
	if e == pgx.ErrNoRows {
		return Policy{}, ErrUnavailable
	}
	if e != nil {
		return Policy{}, e
	}
	var p Policy
	if json.Unmarshal(b, &p) != nil || !policyValid(p) || !p.Enabled {
		return p, ErrUnavailable
	}
	return p, nil
}
func (s *Service) Available(ctx context.Context, tenant, country, currency string) error {
	if !scope(tenant, country) || !regexp.MustCompile(`^[A-Z]{3}$`).MatchString(currency) {
		return ErrInvalid
	}
	if s.ciphers[s.currentKey] == nil || s.sink == nil || s.tasks == nil || s.bridge == nil {
		return ErrUnavailable
	}
	if check, ok := s.sink.(CustomerChannelReadiness); ok {
		if e := check.QCommerceChannelAvailable(ctx, tenant, country); e != nil {
			return ErrUnavailable
		}
	}
	_, e := loadPolicy(ctx, s.pool, tenant, country, currency)
	return e
}
func aad(t, c, task, customer string, revision int64) []byte {
	b, _ := json.Marshal(struct {
		Tenant, Country, Task, Customer string
		Revision                        int64
	}{t, c, task, customer, revision})
	return b
}
func (s *Service) seal(t, c, task, customer, code string, revision int64) ([]byte, error) {
	a := s.ciphers[s.currentKey]
	if a == nil {
		return nil, ErrUnavailable
	}
	nonce := make([]byte, a.NonceSize())
	if _, e := io.ReadFull(rand.Reader, nonce); e != nil {
		return nil, e
	}
	return a.Seal(nonce, nonce, []byte(code), aad(t, c, task, customer, revision)), nil
}
func (s *Service) open(keyID, t, c, task, customer string, revision int64, b []byte) (string, error) {
	a := s.ciphers[keyID]
	if a == nil {
		return "", ErrUnavailable
	}
	if len(b) < a.NonceSize() {
		return "", ErrConflict
	}
	plain, e := a.Open(nil, b[:a.NonceSize()], b[a.NonceSize():], aad(t, c, task, customer, revision))
	if e != nil {
		return "", ErrConflict
	}
	if !regexp.MustCompile(`^[0-9]{6}$`).Match(plain) {
		return "", ErrConflict
	}
	return string(plain), nil
}
func randomCode() (string, error) {
	v, e := rand.Int(rand.Reader, big.NewInt(1000000))
	if e != nil {
		return "", e
	}
	return fmtCode(v.Int64()), nil
}
func randomDifferentCode(old string) (string, error) {
	for i := 0; i < 10; i++ {
		v, e := randomCode()
		if e != nil {
			return "", e
		}
		if v != old {
			return v, nil
		}
	}
	return "", ErrUnavailable
}

// DeliveryCodeDigest is the fulfillment verifier boundary. A keyed, scoped
// digest prevents offline enumeration of the small OTP space after a DB leak.
func (s *Service) DeliveryCodeDigest(key, tenant, country, task, customer string, revision int64, code string) ([]byte, error) {
	secret := s.verificationKeys[key]
	if len(secret) == 0 {
		return nil, ErrUnavailable
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write(aad(tenant, country, task, customer, revision))
	mac.Write([]byte("\n" + code))
	return mac.Sum(nil), nil
}
func fmtCode(v int64) string {
	b := []byte("000000")
	for i := 5; i >= 0; i-- {
		b[i] = byte('0' + v%10)
		v /= 10
	}
	return string(b)
}
