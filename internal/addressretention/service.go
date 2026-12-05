// Package addressretention observes saved address dependencies in the
// transaction owner for point-in-time retention review.
package addressretention

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	ErrInvalid     = errors.New("invalid saved address retention scope")
	ErrForbidden   = errors.New("saved address retention authority required")
	ErrNotFound    = errors.New("saved address unavailable in scope")
	ErrUnavailable = errors.New("saved address retention observation unavailable")
)

type AddressScope struct{ TenantID, Country, CustomerID, AddressID string }

type PolicyDecision string

const (
	PolicyUnavailable PolicyDecision = "UNAVAILABLE"
	PolicyReview      PolicyDecision = "REVIEW"
	PolicyRetain      PolicyDecision = "RETAIN"
)

type Authority struct {
	DeletionEffective bool
	HoldActive        bool
	PolicyDecision    PolicyDecision
}

// Guard authorizes access to the exact scope and reads current deletion,
// policy, and hold facts on the supplied read-only transaction. It must hold
// the relevant authority locks through the observation and avoid external I/O.
type Guard func(context.Context, pgx.Tx, AddressScope) (Authority, error)

type Assessment struct {
	Authority
	ObservedAt         time.Time
	AddressActive      bool
	AddressRevision    int64
	ObservedReferences []string
	TruncatedSources   []string
	ExecutionEnabled   bool
}

type Service struct{ pool *pgxpool.Pool }

func NewService(pool *pgxpool.Pool) (*Service, error) {
	if pool == nil {
		return nil, ErrInvalid
	}
	return &Service{pool: pool}, nil
}

func validID(value string) bool {
	id, err := uuid.Parse(value)
	return err == nil && id != uuid.Nil && id.String() == value
}

func (s AddressScope) valid() bool {
	return (s.Country == "IN" || s.Country == "NG") && validID(s.TenantID) && validID(s.CustomerID) && validID(s.AddressID)
}

const perSourceLimit = 500

func (s *Service) Ready(ctx context.Context) error {
	if ctx == nil {
		return ErrUnavailable
	}
	// Resolve the exact deployed tables and grants with an unservable scope.
	nilID := uuid.Nil.String()
	_, err := observe(s.pool.QueryRow(ctx, inventorySQL, nilID, "ZZ", nilID, nilID, perSourceLimit+1))
	if !errors.Is(err, ErrNotFound) {
		return ErrUnavailable
	}
	return nil
}

// Assess returns bounded, point-in-time reference observations without
// address contents, snapshot payloads, linked IDs, or execution authority.
func (s *Service) Assess(ctx context.Context, scope AddressScope, guard Guard) (Assessment, error) {
	if ctx == nil || !scope.valid() {
		return Assessment{}, ErrInvalid
	}
	if guard == nil {
		return Assessment{}, ErrForbidden
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadOnly})
	if err != nil {
		return Assessment{}, ErrUnavailable
	}
	defer tx.Rollback(ctx)
	authority, err := guard(ctx, tx, scope)
	if err != nil {
		return Assessment{}, err
	}
	switch authority.PolicyDecision {
	case PolicyUnavailable, PolicyReview, PolicyRetain:
	default:
		return Assessment{}, ErrForbidden
	}
	result, err := observe(tx.QueryRow(ctx, inventorySQL, scope.TenantID, scope.Country, scope.CustomerID, scope.AddressID, perSourceLimit+1))
	if err != nil {
		return Assessment{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return Assessment{}, ErrUnavailable
	}
	result.Authority = authority
	return result, nil
}

func observe(row pgx.Row) (Assessment, error) {
	var result Assessment
	err := row.Scan(&result.ObservedAt, &result.AddressActive, &result.AddressRevision, &result.ObservedReferences, &result.TruncatedSources)
	if errors.Is(err, pgx.ErrNoRows) {
		return Assessment{}, ErrNotFound
	}
	if err != nil {
		return Assessment{}, ErrUnavailable
	}
	return result, nil
}
