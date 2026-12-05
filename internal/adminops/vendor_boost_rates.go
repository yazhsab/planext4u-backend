package adminops

import (
	"bytes"
	"context"
	"encoding/json"
	"regexp"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const ActionPublishVendorBoostRate = "PUBLISH_VENDOR_BOOST_RATE"

const maxBoostRateNumber int64 = 9007199254740991

var (
	boostRatePlacement = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)
	boostRateEvidence  = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

func IsVendorBoostRatePublication(c Command) bool {
	return c.Domain == DomainCampaign && c.Action == ActionPublishVendorBoostRate
}

type vendorBoostRateTerms struct {
	Placement        string     `json:"placement_code"`
	DurationSeconds  int32      `json:"duration_seconds"`
	ExpectedRevision *int64     `json:"expected_revision"`
	State            string     `json:"state"`
	Currency         string     `json:"currency"`
	EffectiveAt      time.Time  `json:"effective_at"`
	EvidenceSHA256   string     `json:"evidence_sha256"`
	PriceMinor       *int64     `json:"price_minor"`
	ExpiresAt        *time.Time `json:"expires_at"`
}

func validateVendorBoostRate(c Command, country string, now time.Time) error {
	if !IsVendorBoostRatePublication(c) || !canonicalUUID(c.TargetID) || c.TargetID == uuid.Nil.String() {
		return ErrInvalidRequest
	}
	encoded, err := json.Marshal(c.Payload)
	if err != nil {
		return ErrInvalidRequest
	}
	var terms vendorBoostRateTerms
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&terms) != nil || !boostRatePlacement.MatchString(terms.Placement) || terms.DurationSeconds < 1 ||
		terms.ExpectedRevision == nil || *terms.ExpectedRevision < 0 || *terms.ExpectedRevision >= maxBoostRateNumber ||
		!boostRateEvidence.MatchString(terms.EvidenceSHA256) || terms.EvidenceSHA256 == "0000000000000000000000000000000000000000000000000000000000000000" ||
		terms.EffectiveAt.IsZero() || terms.EffectiveAt.Nanosecond()%1000 != 0 ||
		!(country == "IN" && terms.Currency == "INR" || country == "NG" && terms.Currency == "NGN") {
		return ErrInvalidRequest
	}
	switch terms.State {
	case "AVAILABLE":
		if len(c.Payload) != 9 || terms.PriceMinor == nil || *terms.PriceMinor < 1 || *terms.PriceMinor > maxBoostRateNumber ||
			terms.ExpiresAt == nil || terms.ExpiresAt.Nanosecond()%1000 != 0 || !terms.ExpiresAt.After(terms.EffectiveAt) {
			return ErrInvalidRequest
		}
	case "PAUSED":
		if len(c.Payload) != 7 || terms.PriceMinor != nil || terms.ExpiresAt != nil {
			return ErrInvalidRequest
		}
	default:
		return ErrInvalidRequest
	}
	if !terms.EffectiveAt.After(now) {
		return ErrRevisionConflict
	}
	return nil
}

// EnableVendorBoostRates is called during startup when governed publication is enabled.
func (s *PostgresService) EnableVendorBoostRates(policy PromotionPolicyAuthorizer) error {
	if policy == nil || s.vendorBoostRatePolicy != nil {
		return ErrInvalidRequest
	}
	s.vendorBoostRatePolicy = policy
	return nil
}

func (s *PostgresService) VendorBoostRatesReady(ctx context.Context) error {
	var ready bool
	if err := s.pool.QueryRow(ctx, `SELECT supply.vendor_boost_rate_governance_ready()
		AND has_function_privilege(current_user,'supply.publish_approved_vendor_boost_rate(uuid,text,uuid,text,uuid,uuid)','EXECUTE')
		AND NOT has_table_privilege(current_user,'supply.boost_placement_rate_cards','INSERT,UPDATE,DELETE,TRUNCATE')`).Scan(&ready); err != nil || !ready {
		return ErrExecutionFailed
	}
	return nil
}

func (s *PostgresService) approveVendorBoostRate(ctx context.Context, p Principal, c Change, finalize func(context.Context, pgx.Tx) error) error {
	if s.vendorBoostRatePolicy == nil || !s.authz.hasAuthorizer() || !p.PolicyEvaluated || !p.PolicyPermissions["COMMUNICATIONS:PUBLISH"] {
		return ErrForbidden
	}
	if err := validateVendorBoostRate(c.Command, p.Country, s.clock().UTC()); err != nil {
		return err
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return ErrExecutionFailed
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.vendorBoostRatePolicy.AuthorizePromotion(ctx, tx, p, c); err != nil {
		return err
	}
	if err := finalize(ctx, tx); err != nil {
		if err == ErrRevisionConflict {
			return err
		}
		return ErrExecutionFailed
	}
	var result string
	if err := tx.QueryRow(ctx, `SELECT supply.publish_approved_vendor_boost_rate($1,$2,$3,$4,$5,$6)`,
		p.TenantID, p.Country, c.Command.TargetID, c.ID, c.RequestedBy, p.SubjectID).Scan(&result); err != nil {
		return ErrExecutionFailed
	}
	switch result {
	case "OK":
		if tx.Commit(ctx) != nil {
			return ErrExecutionFailed
		}
		return nil
	case "CONFLICT":
		return ErrRevisionConflict
	case "FORBIDDEN":
		return ErrForbidden
	case "INVALID":
		return ErrInvalidRequest
	default:
		return ErrExecutionFailed
	}
}
