package adminops

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const ActionApproveCarrierConsignment = "APPROVE_CARRIER_CONSIGNMENT"

var (
	ErrCarrierApprovalEvidence = errors.New("current verified carrier consignment evidence is required")
	carrierReference           = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
	carrierDigest              = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

func IsCarrierConsignmentApproval(c Command) bool {
	return c.Domain == DomainOrder && c.Action == ActionApproveCarrierConsignment
}

type CarrierConsignmentAuthorizer interface {
	AuthorizeCarrierConsignment(context.Context, pgx.Tx, Principal, Change) error
}

type carrierApprovalTerms struct {
	CustomerID            string  `json:"customer_id"`
	VendorID              string  `json:"vendor_id"`
	ShipmentID            *string `json:"shipment_id"`
	OrderingRevision      int64   `json:"ordering_revision"`
	AuthorityID           string  `json:"authority_id"`
	GenerationID          string  `json:"generation_id"`
	ConsignmentReference  string  `json:"consignment_reference"`
	ProviderRecordSHA256  string  `json:"provider_record_sha256"`
	VerificationKeySHA256 string  `json:"verification_key_sha256"`
}

func validateCarrierConsignment(c Command, p Principal) error {
	if !IsCarrierConsignmentApproval(c) || !carrierUUID(c.TargetID) || (p.Country != "IN" && p.Country != "NG") || len(c.Payload) != 9 {
		return ErrInvalidRequest
	}
	encoded, err := json.Marshal(c.Payload)
	if err != nil {
		return ErrInvalidRequest
	}
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.DisallowUnknownFields()
	var terms carrierApprovalTerms
	if decoder.Decode(&terms) != nil || !carrierUUID(terms.CustomerID) || !carrierUUID(terms.VendorID) || !carrierUUID(terms.GenerationID) ||
		terms.ShipmentID == nil || (*terms.ShipmentID != "" && !carrierUUID(*terms.ShipmentID)) ||
		terms.OrderingRevision < 1 || terms.OrderingRevision > 9007199254740991 ||
		!carrierReference.MatchString(terms.AuthorityID) || !carrierReference.MatchString(terms.ConsignmentReference) ||
		!carrierDigest.MatchString(terms.ProviderRecordSHA256) || terms.ProviderRecordSHA256 == strings.Repeat("0", 64) ||
		!carrierDigest.MatchString(terms.VerificationKeySHA256) || terms.VerificationKeySHA256 == strings.Repeat("0", 64) {
		return ErrInvalidRequest
	}
	if p.SubjectID == terms.CustomerID || p.SubjectID == terms.VendorID {
		return ErrForbidden
	}
	return nil
}

func carrierUUID(value string) bool {
	return canonicalUUID(value) && value != uuid.Nil.String()
}

const issueCarrierConsignment = "ordering.issue_current_carrier_consignment(uuid,text,uuid,text,uuid,uuid)"

func (service *PostgresService) EnableCarrierConsignmentApprovals(policy CarrierConsignmentAuthorizer, restrictedPools ...*pgxpool.Pool) error {
	if policy == nil || service.carrierConsignmentPolicy != nil || len(restrictedPools) > 1 ||
		len(restrictedPools) == 1 && restrictedPools[0] == nil {
		return ErrInvalidRequest
	}
	if len(restrictedPools) == 1 {
		service.carrierConsignmentPool = restrictedPools[0]
	}
	service.carrierConsignmentPolicy = policy
	return nil
}

func (service *PostgresService) carrierApprovalPool() *pgxpool.Pool {
	if service.carrierConsignmentPool != nil {
		return service.carrierConsignmentPool
	}
	return service.pool
}

func (service *PostgresService) CarrierConsignmentApprovalsReady(ctx context.Context) error {
	var ready bool
	const probe = `SELECT COALESCE(current_user='planext4u_admin_runtime'
		AND ordering.carrier_checkout_funding_ready()
		AND ordering.carrier_retained_funding_ready()
		AND has_function_privilege(to_regprocedure($1),'EXECUTE')
		AND NOT has_function_privilege('planext4u_transaction_runtime',to_regprocedure($1),'EXECUTE')
		AND (SELECT count(*)=4 FROM (VALUES
			(to_regclass('ordering.carrier_consignment_evidence_reservations')),
			(to_regclass('ordering.carrier_product_custody_authorizations')),
			(to_regclass('ordering.carrier_consignment_governance_receipts')),
			(to_regclass('ordering.carrier_consignment_verified_observations'))
		) private_table(oid) WHERE oid IS NOT NULL
			AND NOT has_any_column_privilege(oid,'SELECT,INSERT,UPDATE,REFERENCES')
			AND NOT has_table_privilege(oid,'DELETE,TRUNCATE,TRIGGER,MAINTAIN')),false)`
	if err := service.carrierApprovalPool().QueryRow(ctx, probe, issueCarrierConsignment).Scan(&ready); err != nil || !ready {
		return ErrExecutionFailed
	}
	return nil
}

func (service *PostgresService) approveCarrierConsignment(ctx context.Context, p Principal, c Change, finalize func(context.Context, pgx.Tx) error) error {
	if err := validateCarrierConsignment(c.Command, p); err != nil {
		return err
	}
	tx, err := service.carrierApprovalPool().BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return ErrExecutionFailed
	}
	defer tx.Rollback(ctx)
	if err := service.carrierConsignmentPolicy.AuthorizeCarrierConsignment(ctx, tx, p, c); err != nil {
		return err
	}
	command, err := json.Marshal(c.Command)
	if err != nil {
		return ErrInvalidRequest
	}
	var current bool
	const lockCommand = `SELECT true FROM admin.changes WHERE id=$1 AND tenant_id=$2 AND country=$3 AND requested_by=$4
		AND revision=$5 AND command=$6::jsonb AND status='PENDING_APPROVAL' FOR UPDATE NOWAIT`
	if err := tx.QueryRow(ctx, lockCommand, c.ID, c.TenantID, c.Country, c.RequestedBy, c.Revision, command).Scan(&current); err != nil || !current {
		if errors.Is(err, pgx.ErrNoRows) || carrierConcurrent(err) {
			return ErrRevisionConflict
		}
		return ErrExecutionFailed
	}
	if err := finalize(ctx, tx); err != nil {
		return err
	}
	var approval string
	const issue = `SELECT COALESCE(ordering.issue_current_carrier_consignment($1,$2,$3,$4,$5,$6)::text,'')`
	if err := tx.QueryRow(ctx, issue, p.TenantID, p.Country, c.Command.TargetID, c.ID, c.RequestedBy, p.SubjectID).Scan(&approval); err != nil {
		if carrierConcurrent(err) {
			return ErrRevisionConflict
		}
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "P0002" {
			return ErrCarrierApprovalEvidence
		}
		return ErrExecutionFailed
	}
	if approval == "" {
		return ErrCarrierApprovalEvidence
	}
	if !carrierUUID(approval) || tx.Commit(ctx) != nil {
		return ErrExecutionFailed
	}
	return nil
}

func carrierConcurrent(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && (pgErr.Code == "40001" || pgErr.Code == "55P03" || pgErr.Code == "23505")
}
