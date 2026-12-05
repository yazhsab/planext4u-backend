package carrier

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const ConsignmentVerifierRole = "planext4u_carrier_consignment_verifier_runtime"
const ConsignmentObservationProcedure = "ordering.record_verified_carrier_consignment_observation(uuid,text,uuid,uuid,uuid,uuid,bigint,text,uuid,text,text,text,text,text,timestamptz,timestamptz)"

type ConsignmentObservation struct {
	ID         string
	ObservedAt time.Time
	Replayed   bool
}

// ConsignmentObservationService authenticates the provider's signed document
// before using the isolated PostgreSQL capability. Human approval and order
// binding are separate owner operations.
type ConsignmentObservationService struct {
	verifier *ConsignmentEvidenceVerifier
	pool     *pgxpool.Pool
}

func NewConsignmentObservationService(config ConsignmentEvidenceConfig, pool *pgxpool.Pool, clock func() time.Time) (*ConsignmentObservationService, error) {
	if !config.Enabled {
		return &ConsignmentObservationService{}, nil
	}
	if pool == nil {
		return nil, ErrUnavailable
	}
	verifier, err := NewConsignmentEvidenceVerifier(config, clock)
	if err != nil {
		return nil, err
	}
	return &ConsignmentObservationService{verifier: verifier, pool: pool}, nil
}

func (s *ConsignmentObservationService) Ready(ctx context.Context) error {
	if s.pool == nil {
		return nil
	}
	const query = `SELECT COALESCE(current_user=$1 AND has_function_privilege(to_regprocedure($2),'EXECUTE')
		AND NOT has_function_privilege('planext4u_admin_runtime',to_regprocedure($2),'EXECUTE')
		AND NOT has_function_privilege('planext4u_transaction_runtime',to_regprocedure($2),'EXECUTE')
		AND NOT has_table_privilege(to_regclass('ordering.carrier_consignment_verified_observations'),'SELECT,INSERT,UPDATE,DELETE,TRUNCATE')
		AND NOT has_table_privilege(to_regclass('ordering.carrier_consignment_evidence_reservations'),'SELECT,INSERT,UPDATE,DELETE,TRUNCATE')
		AND NOT has_table_privilege(to_regclass('ordering.carrier_product_custody_authorizations'),'SELECT,INSERT,UPDATE,DELETE,TRUNCATE'),false)`
	var ready bool
	if err := s.pool.QueryRow(ctx, query, ConsignmentVerifierRole, ConsignmentObservationProcedure).Scan(&ready); err != nil || !ready {
		return ErrUnavailable
	}
	return nil
}

// Record verifies an independently pinned Ed25519 signature and commits an
// opaque observation. Stable source uniqueness is spent later by governance.
func (s *ConsignmentObservationService) Record(ctx context.Context, request CustodyRequest, evidence SignedConsignmentEvidence) (ConsignmentObservation, error) {
	if s.pool == nil {
		return ConsignmentObservation{}, ErrDisabled
	}
	verified, err := s.verifier.Verify(request, evidence)
	if err != nil {
		return ConsignmentObservation{}, err
	}
	// A provider observation is not a final reservation. PostgreSQL checks
	// observation replay independently, while this call rechecks freshness.
	receipt, _, err := verified.CheckPrior(nil)
	if err != nil {
		return ConsignmentObservation{}, err
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return ConsignmentObservation{}, databaseError(err)
	}
	defer tx.Rollback(ctx)
	scope := receipt.Request.Scope
	const record = `SELECT observation_id::text,observed_at,replayed FROM ordering.record_verified_carrier_consignment_observation(
		$1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)`
	var result ConsignmentObservation
	if err := tx.QueryRow(ctx, record, scope.TenantID, scope.Country, scope.CustomerID, scope.VendorID, scope.OrderID,
		shipmentArg(scope.ShipmentID), receipt.Request.ExpectedRevision, receipt.Request.AuthorityID, receipt.Request.GenerationID,
		receipt.Request.ConsignmentReference, receipt.EvidenceReference, receipt.ProviderRecordSHA256, receipt.VerificationKeySHA256,
		receipt.AttestationSHA256, receipt.IssuedAt, receipt.ExpiresAt).Scan(&result.ID, &result.ObservedAt, &result.Replayed); err != nil {
		return ConsignmentObservation{}, databaseError(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return ConsignmentObservation{}, databaseError(err)
	}
	result.ObservedAt = result.ObservedAt.UTC()
	return result, nil
}
