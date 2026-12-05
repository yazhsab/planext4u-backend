// Package carrier records provider-authenticated custody for prepaid Product shipments.
// Its observations do not advance Ordering. A caller must install a separate
// Ordering acknowledgement authority before a carrier delivery can complete.
package carrier

import (
	"context"
	"crypto/sha256"
	"errors"
	"regexp"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	ErrDisabled     = errors.New("carrier custody is disabled")
	ErrInvalid      = errors.New("invalid carrier custody input")
	ErrUnauthorized = errors.New("carrier authentication failed")
	ErrNotFound     = errors.New("carrier custody binding was not found")
	ErrConflict     = errors.New("carrier custody evidence conflicts with the original binding")
	ErrUnavailable  = errors.New("carrier custody authority is unavailable")
)

const maxExactInteger = 1<<53 - 1

var referencePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
var digestPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)

type Authority struct {
	ID           string
	GenerationID string
	TenantID     string
	Country      string
	SigningKey   []byte
}

type Config struct {
	Enabled     bool
	Authorities []Authority
}

// ShipmentScope uses an empty ShipmentID only for Ordering's aggregate,
// unpartitioned Product. A partitioned order always uses its exact shipment.
type ShipmentScope struct {
	TenantID   string
	Country    string
	CustomerID string
	VendorID   string
	OrderID    string
	ShipmentID string
}

type CustodyRequest struct {
	Scope                ShipmentScope
	ExpectedRevision     int64
	AuthorityID          string
	GenerationID         string
	ConsignmentReference string
}

type VerifiedCustody struct {
	Request           CustodyRequest
	FulfillmentMode   string
	OrderingState     string
	PaymentID         string
	PaymentMethod     string
	PaymentState      string
	Currency          string
	OrderTotalMinor   int64
	CapturedMinor     int64
	WalletPoints      int64
	CashWalletMinor   int64
	AuthorizationHash string
}

// CustodyVerifier is a trusted database owner port. It must independently
// authorize the configured carrier account, generation and consignment against
// the exact current Ordering shipment and captured prepaid Payment. It holds
// source locks on tx through commit and does not call network dependencies.
// Runtime assembly must never supply caller assertions as verified facts.
type CustodyVerifier interface {
	VerifyPrepaidStandard(context.Context, pgx.Tx, CustodyRequest) (VerifiedCustody, error)
}

type State string

const (
	StateBound               State = "BOUND"
	StateInCustody           State = "IN_CUSTODY"
	StateInTransit           State = "IN_TRANSIT"
	StateAwaitingOrderingAck State = "AWAITING_ORDERING_ACK"
	StateException           State = "EXCEPTION"
)

// Status deliberately excludes tracking and proof references, shopper and
// merchant IDs, provider keys, money, and callback data.
type Status struct {
	BindingID string    `json:"binding_id"`
	State     State     `json:"state"`
	UpdatedAt time.Time `json:"updated_at"`
	Replayed  bool      `json:"replayed,omitempty"`
}

type authorityKey struct{ id, generation string }

type Service struct {
	enabled     bool
	authorities map[authorityKey]Authority
	pool        *pgxpool.Pool
	verify      CustodyVerifier
	now         func() time.Time
}

func New(config Config, pool *pgxpool.Pool, verifier CustodyVerifier, clock func() time.Time) (*Service, error) {
	if !config.Enabled {
		return &Service{}, nil
	}
	if pool == nil || verifier == nil || len(config.Authorities) == 0 || len(config.Authorities) > 32 {
		return nil, ErrUnavailable
	}
	if clock == nil {
		clock = time.Now
	}
	accounts, err := configuredAuthorities(config.Authorities)
	if err != nil {
		return nil, err
	}
	return &Service{enabled: true, authorities: accounts, pool: pool, verify: verifier, now: clock}, nil
}

func configuredAuthorities(authorities []Authority) (map[authorityKey]Authority, error) {
	accounts := make(map[authorityKey]Authority, len(authorities))
	keys := make(map[[sha256.Size]byte]bool, len(authorities))
	for _, account := range authorities {
		key := authorityKey{account.ID, account.GenerationID}
		keyDigest := sha256.Sum256(account.SigningKey)
		if !referencePattern.MatchString(account.ID) || !validUUID(account.GenerationID) || !validUUID(account.TenantID) ||
			!validCountry(account.Country) || len(account.SigningKey) < 32 || len(account.SigningKey) > 128 ||
			accounts[key].ID != "" || keys[keyDigest] {
			return nil, ErrInvalid
		}
		account.SigningKey = append([]byte(nil), account.SigningKey...)
		accounts[key] = account
		keys[keyDigest] = true
	}
	return accounts, nil
}

func (s *Service) Ready(ctx context.Context) error {
	if !s.enabled {
		return nil
	}
	var installed bool
	const ready = `SELECT COALESCE(has_table_privilege(to_regclass('fulfillment.carrier_product_bindings'),'SELECT')
		AND has_table_privilege(to_regclass('fulfillment.carrier_product_bindings'),'INSERT')
		AND has_table_privilege(to_regclass('fulfillment.carrier_product_events'),'SELECT')
		AND has_table_privilege(to_regclass('fulfillment.carrier_product_events'),'INSERT')
		AND (SELECT count(*)=10 FROM pg_trigger t JOIN (VALUES
			('delivery_tasks','saved_address_delivery_write_fence','fence_saved_address_delivery_mutation'),
			('delivery_tasks','carrier_product_task_fence','enforce_carrier_product_order_fence'),
			('carrier_product_bindings','carrier_product_binding_fence','enforce_carrier_product_order_fence'),
			('carrier_product_bindings','carrier_product_bindings_immutable','reject_carrier_product_history_mutation'),
			('carrier_product_bindings','carrier_product_bindings_no_truncate','reject_carrier_product_history_mutation'),
			('carrier_product_events','carrier_product_event_fence','enforce_carrier_product_event'),
			('carrier_product_events','carrier_product_events_immutable','reject_carrier_product_history_mutation'),
			('carrier_product_events','carrier_product_events_no_truncate','reject_carrier_product_history_mutation'),
			('product_delivery_custody','product_delivery_custody_immutable','reject_carrier_product_history_mutation'),
			('product_delivery_custody','product_delivery_custody_no_truncate','reject_carrier_product_history_mutation')
		) expected(table_name,trigger_name,function_name) ON t.tgname=expected.trigger_name
			AND t.tgrelid=to_regclass('fulfillment.'||expected.table_name)
			AND t.tgfoid=to_regprocedure('fulfillment.'||expected.function_name||'()')
		WHERE t.tgenabled='A' AND NOT t.tgisinternal),false)`
	if err := s.pool.QueryRow(ctx, ready).Scan(&installed); err != nil || !installed {
		return ErrUnavailable
	}
	return nil
}

func (s *Service) Bind(ctx context.Context, request CustodyRequest) (Status, error) {
	if !s.enabled {
		return Status{}, ErrDisabled
	}
	if !validScope(request.Scope) || request.ExpectedRevision < 1 || request.ExpectedRevision > maxExactInteger ||
		!referencePattern.MatchString(request.AuthorityID) || !validUUID(request.GenerationID) ||
		!referencePattern.MatchString(request.ConsignmentReference) {
		return Status{}, ErrInvalid
	}
	account, found := s.authorities[authorityKey{request.AuthorityID, request.GenerationID}]
	if !found || !authorityScope(account, request.Scope) {
		return Status{}, ErrUnauthorized
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return Status{}, databaseError(err)
	}
	defer tx.Rollback(ctx)
	proof, err := s.verify.VerifyPrepaidStandard(ctx, tx, request)
	if err != nil {
		return Status{}, databaseError(err)
	}
	if !validCustody(request, proof) {
		return Status{}, ErrConflict
	}
	if err = tryLock(ctx, tx, orderFence(request.Scope)); err != nil {
		return Status{}, err
	}
	original, err := bindingForScope(ctx, tx, request.Scope)
	if err == nil {
		if !original.sameBinding(request, proof) {
			return Status{}, ErrConflict
		}
		status, err := currentStatus(ctx, tx, original)
		status.Replayed = true
		return status, err
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return Status{}, databaseError(err)
	}
	bindingID, now := uuid.NewString(), s.now().UTC().Truncate(time.Microsecond)
	const insert = `INSERT INTO fulfillment.carrier_product_bindings (id,tenant_id,country,customer_identity_id,vendor_identity_id,
		order_id,shipment_id,ordering_revision,authority_id,generation_id,consignment_reference,payment_id,payment_method,
		captured_minor,currency,authorization_sha256,bound_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)`
	scope := request.Scope
	if _, err = tx.Exec(ctx, insert, bindingID, scope.TenantID, scope.Country, scope.CustomerID, scope.VendorID, scope.OrderID,
		shipmentArg(scope.ShipmentID), request.ExpectedRevision, request.AuthorityID, request.GenerationID, request.ConsignmentReference,
		proof.PaymentID, proof.PaymentMethod, proof.CapturedMinor, proof.Currency, proof.AuthorizationHash, now); err != nil {
		return Status{}, databaseError(err)
	}
	if err = tx.Commit(ctx); err != nil {
		return Status{}, databaseError(err)
	}
	return Status{BindingID: bindingID, State: StateBound, UpdatedAt: now}, nil
}

func (s *Service) ReadStatus(ctx context.Context, scope ShipmentScope) (Status, error) {
	if !s.enabled {
		return Status{}, ErrDisabled
	}
	if !validScope(scope) {
		return Status{}, ErrInvalid
	}
	binding, err := bindingForScope(ctx, s.pool, scope)
	if err != nil {
		return Status{}, databaseError(err)
	}
	account, found := s.authorities[authorityKey{binding.authority, binding.generation}]
	if !found || !authorityScope(account, scope) {
		return Status{}, ErrNotFound
	}
	return currentStatus(ctx, s.pool, binding)
}

type reader interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

type bindingRow struct {
	id, tenant, country, authority, generation, consignment, paymentID, method, currency, authorizationHash string
	revision, capturedMinor                                                                                 int64
	boundAt                                                                                                 time.Time
}

const bindingFields = `SELECT id::text,tenant_id::text,country,authority_id,generation_id::text,consignment_reference,payment_id::text,
	payment_method,currency,authorization_sha256,ordering_revision,captured_minor,bound_at FROM fulfillment.carrier_product_bindings`

func bindingForScope(ctx context.Context, query reader, scope ShipmentScope) (bindingRow, error) {
	return readBinding(query.QueryRow(ctx, bindingFields+` WHERE tenant_id=$1 AND country=$2 AND order_id=$3
		AND shipment_id IS NOT DISTINCT FROM $4::uuid AND customer_identity_id=$5 AND vendor_identity_id=$6`,
		scope.TenantID, scope.Country, scope.OrderID, shipmentArg(scope.ShipmentID), scope.CustomerID, scope.VendorID))
}

func readBinding(row pgx.Row) (bindingRow, error) {
	var value bindingRow
	err := row.Scan(&value.id, &value.tenant, &value.country, &value.authority, &value.generation, &value.consignment,
		&value.paymentID, &value.method, &value.currency, &value.authorizationHash, &value.revision, &value.capturedMinor, &value.boundAt)
	return value, err
}

func (b bindingRow) sameBinding(request CustodyRequest, proof VerifiedCustody) bool {
	return b.authority == request.AuthorityID && b.generation == request.GenerationID && b.consignment == request.ConsignmentReference &&
		b.revision == request.ExpectedRevision && b.paymentID == proof.PaymentID && b.method == proof.PaymentMethod &&
		b.currency == proof.Currency && b.authorizationHash == proof.AuthorizationHash && b.capturedMinor == proof.CapturedMinor
}

func currentStatus(ctx context.Context, query reader, binding bindingRow) (Status, error) {
	var stage string
	var observed time.Time
	err := query.QueryRow(ctx, `SELECT stage,observed_at FROM fulfillment.carrier_product_events WHERE binding_id=$1
		ORDER BY sequence DESC LIMIT 1`, binding.id).Scan(&stage, &observed)
	if errors.Is(err, pgx.ErrNoRows) {
		return Status{BindingID: binding.id, State: StateBound, UpdatedAt: binding.boundAt.UTC()}, nil
	}
	if err != nil {
		return Status{}, databaseError(err)
	}
	return observedStatus(binding.id, stage, observed, false), nil
}

func validCustody(request CustodyRequest, proof VerifiedCustody) bool {
	return proof.Request == request && proof.FulfillmentMode == "STANDARD" && proof.OrderingState == "READY_FOR_HANDOVER" &&
		validUUID(proof.PaymentID) && digestPattern.MatchString(proof.AuthorizationHash) &&
		(proof.PaymentState == "CAPTURED" || proof.PaymentState == "RECONCILED") && proof.CapturedMinor > 0 &&
		proof.CapturedMinor <= maxExactInteger && proof.OrderTotalMinor == proof.CapturedMinor && proof.WalletPoints == 0 && proof.CashWalletMinor == 0 &&
		(request.Scope.Country == "IN" && proof.PaymentMethod == "RAZORPAY" && proof.Currency == "INR" ||
			request.Scope.Country == "NG" && proof.PaymentMethod == "PAYSTACK" && proof.Currency == "NGN")
}

func validScope(scope ShipmentScope) bool {
	return validUUID(scope.TenantID) && validCountry(scope.Country) && validUUID(scope.CustomerID) && validUUID(scope.VendorID) &&
		validUUID(scope.OrderID) && (scope.ShipmentID == "" || validUUID(scope.ShipmentID))
}

func validUUID(value string) bool {
	id, err := uuid.Parse(value)
	return err == nil && id != uuid.Nil && id.String() == value
}

func validCountry(value string) bool { return value == "IN" || value == "NG" }

func authorityScope(authority Authority, scope ShipmentScope) bool {
	return authority.TenantID == scope.TenantID && authority.Country == scope.Country
}

func shipmentArg(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func orderFence(scope ShipmentScope) string {
	return "saved-address-delivery:" + scope.TenantID + ":" + scope.Country + ":" + scope.OrderID
}

func tryLock(ctx context.Context, tx pgx.Tx, key string) error {
	var locked bool
	if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended($1,0))`, key).Scan(&locked); err != nil || !locked {
		return ErrUnavailable
	}
	return nil
}

func databaseError(err error) error {
	for _, known := range []error{ErrDisabled, ErrInvalid, ErrUnauthorized, ErrNotFound, ErrConflict, ErrUnavailable} {
		if errors.Is(err, known) {
			return known
		}
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && (pgErr.Code == "23505" || pgErr.Code == "23514" || pgErr.Code == "23503") {
		return ErrConflict
	}
	return ErrUnavailable
}
