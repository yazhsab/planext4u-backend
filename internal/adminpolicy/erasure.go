package adminpolicy

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/erasurepolicy"
)

func lockErasureAdminPolicy(ctx context.Context, tx pgx.Tx, tenant, country, jurisdiction string) error {
	countries := []string{country}
	if jurisdiction == erasurepolicy.Global {
		if country != "IN" {
			return adminops.ErrForbidden
		}
		countries = []string{"IN"}
	}
	keys := []string{"admin-policy:GLOBAL:*"}
	for _, value := range countries {
		keys = append(keys, "admin-policy:"+tenant+":"+value)
	}
	for _, key := range keys {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended($1,0))`, key); err != nil {
			return err
		}
	}
	return nil
}

// Account records are global within the tenant, while this product launches
// only in India. The selected India scope must grant current managed global
// authority; token roles and foreign-country bindings cannot substitute it.
func allowGlobalErasure(ctx context.Context, tx pgx.Tx, tenant, country, subject, action string) error {
	if country != "IN" {
		return adminops.ErrForbidden
	}
	access, err := evaluate(ctx, tx, tenant, "IN", subject, nil)
	if err != nil {
		return err
	}
	if !access.Managed || !access.Capabilities[CapabilityGlobal] || !access.Capabilities[adminops.CapabilityPolicy] || !access.Allows(ProgramSetup, action) {
		return adminops.ErrForbidden
	}
	return nil
}

func erasureMFA(ctx context.Context, tx pgx.Tx, p adminops.Principal, clock func() time.Time) error {
	var now time.Time
	if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return err
	}
	if local := clock().UTC(); local.After(now) {
		now = local
	}
	mfa := false
	for _, method := range p.AuthMethods {
		switch strings.ToLower(method) {
		case "mfa", "webauthn", "totp":
			mfa = true
		}
	}
	if age := now.Sub(p.AuthenticatedAt.UTC()); !mfa || age < -time.Minute || age > 5*time.Minute {
		return adminops.ErrFreshMFARequired
	}
	return nil
}

func (s *Service) AuthorizeErasureMutation(ctx context.Context, tx pgx.Tx, p adminops.Principal, c adminops.Change, jurisdiction string) error {
	if tx == nil || !scope(p.TenantID, p.Country) || !identifier(p.SubjectID) || !identifier(c.RequestedBy) ||
		p.TenantID != c.TenantID || p.Country != c.Country || p.SubjectID == c.RequestedBy ||
		c.Status != adminops.StatusPending || c.Command.Domain != adminops.DomainPolicy || !erasurepolicy.IsAction(c.Command.Action) ||
		(jurisdiction != p.Country && jurisdiction != erasurepolicy.Global) {
		return adminops.ErrForbidden
	}
	if err := lockErasureAdminPolicy(ctx, tx, p.TenantID, p.Country, jurisdiction); err != nil {
		return err
	}
	var saved []byte
	err := tx.QueryRow(ctx, `SELECT command FROM configuration.admin_authorization_snapshots
		WHERE change_id=$1 AND tenant_id=$2 AND country=$3 AND subject_id=$4`, c.ID, p.TenantID, p.Country, c.RequestedBy).Scan(&saved)
	if errors.Is(err, pgx.ErrNoRows) {
		return adminops.ErrForbidden
	}
	if err != nil {
		return err
	}
	wanted, err := json.Marshal(c.Command)
	if err != nil || !sameJSON(saved, wanted) {
		return adminops.ErrForbidden
	}
	if jurisdiction == erasurepolicy.Global {
		for _, subject := range []string{c.RequestedBy, p.SubjectID} {
			if err = allowGlobalErasure(ctx, tx, p.TenantID, p.Country, subject, Publish); err != nil {
				return err
			}
		}
	} else {
		requester, err := requesterAccess(ctx, tx, c)
		if err != nil {
			return err
		}
		approver, err := evaluate(ctx, tx, p.TenantID, p.Country, p.SubjectID, p.Roles)
		if err != nil {
			return err
		}
		if !permits(requester, c.Command, false) || !permits(approver, c.Command, false) {
			return adminops.ErrForbidden
		}
		if erasurepolicy.IsExecutionAction(c.Command.Action) && (!requester.Managed || !approver.Managed) {
			return adminops.ErrForbidden
		}
	}
	// The lock waits and current policy reads precede the database clock check.
	return erasureMFA(ctx, tx, p, s.clock)
}

func (s *Service) AuthorizeErasureRead(ctx context.Context, tx pgx.Tx, p adminops.Principal, jurisdiction string, subjectPreview bool) error {
	if tx == nil || !scope(p.TenantID, p.Country) || !identifier(p.SubjectID) ||
		(jurisdiction != p.Country && jurisdiction != erasurepolicy.Global) {
		return adminops.ErrForbidden
	}
	if err := lockErasureAdminPolicy(ctx, tx, p.TenantID, p.Country, jurisdiction); err != nil {
		return err
	}
	if jurisdiction == erasurepolicy.Global {
		if err := allowGlobalErasure(ctx, tx, p.TenantID, p.Country, p.SubjectID, Read); err != nil {
			return err
		}
	} else {
		access, err := evaluate(ctx, tx, p.TenantID, p.Country, p.SubjectID, p.Roles)
		if err != nil {
			return err
		}
		if !access.Capabilities[adminops.CapabilityPolicy] || !access.Allows(ProgramSetup, Read) {
			return adminops.ErrForbidden
		}
	}
	if subjectPreview {
		return erasureMFA(ctx, tx, p, s.clock)
	}
	return nil
}

func (s *Service) AuthorizeCountryErasureStatus(ctx context.Context, tx pgx.Tx, p adminops.Principal) error {
	if err := s.AuthorizeErasureRead(ctx, tx, p, p.Country, false); err != nil {
		return err
	}
	access, err := evaluate(ctx, tx, p.TenantID, p.Country, p.SubjectID, p.Roles)
	if err != nil {
		return err
	}
	if !access.Managed {
		return adminops.ErrForbidden
	}
	return nil
}

// SetErasureRegistryEnabled is startup configuration; call it before serving
// requests. Historical operation reads and rejection remain available.
func (s *Service) SetErasureRegistryEnabled(enabled bool) {
	s.erasureRegistryEnabled = enabled
}

func (s *Service) SetNotificationPreferenceErasureEnabled(enabled bool) {
	s.notificationPreferenceErasureEnabled = enabled
}

func (s *Service) SetCountryErasureEnabled(savedAddresses, privateMedia bool) {
	s.savedAddressErasureEnabled, s.privateMediaErasureEnabled = savedAddresses, privateMedia
}

func (s *Service) SetReadyIdentityDocumentErasureEnabled(enabled bool) {
	s.readyIdentityDocumentErasureEnabled = enabled
}

func (s *Service) SetUnusedDeliverySignatureErasureEnabled(enabled bool) {
	s.unusedDeliverySignatureErasureEnabled = enabled
}

func (s *Service) SetUnusedDeliveryPhotoTombstoneEnabled(enabled bool) {
	s.unusedDeliveryPhotoTombstoneEnabled = enabled
}

func (s *Service) SetBoundDeliveryPhotoErasureEnabled(enabled bool) {
	s.boundDeliveryPhotoErasureEnabled = enabled
}

func (s *Service) SetBoundDeliverySignatureErasureEnabled(enabled bool) {
	s.boundDeliverySignatureErasureEnabled = enabled
}

func (s *Service) SetBoundDeliverySignatureRestoreRecoveryEnabled(enabled bool) {
	s.boundSignatureRecoveryEnabled = enabled
}

func (s *Service) SetBoundDeliveryPhotoRestoreRecoveryEnabled(enabled bool) {
	s.boundPhotoRecoveryEnabled = enabled
}
