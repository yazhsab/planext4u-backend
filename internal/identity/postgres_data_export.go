package identity

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

func (repository *PostgresRepository) ExportSnapshot(ctx context.Context, trusted TrustedIdentity, now time.Time) (DataExport, error) {
	return repository.exportSnapshot(ctx, trusted, now, 1)
}

func (repository *PostgresRepository) ExportSnapshotV2(ctx context.Context, trusted TrustedIdentity, now time.Time) (DataExport, error) {
	return repository.exportSnapshot(ctx, trusted, now, 2)
}

func (repository *PostgresRepository) ExportSnapshotV3(ctx context.Context, trusted TrustedIdentity, now time.Time) (DataExport, error) {
	return repository.exportSnapshot(ctx, trusted, now, 3)
}

func (repository *PostgresRepository) ExportSnapshotV4(ctx context.Context, trusted TrustedIdentity, now time.Time) (DataExport, error) {
	return repository.exportSnapshot(ctx, trusted, now, 4)
}

func (repository *PostgresRepository) ExportSnapshotV5(ctx context.Context, trusted TrustedIdentity, now time.Time) (DataExport, error) {
	return repository.exportSnapshot(ctx, trusted, now, 5)
}

func (repository *PostgresRepository) ExportSnapshotV6(ctx context.Context, trusted TrustedIdentity, now time.Time) (DataExport, error) {
	return repository.exportSnapshot(ctx, trusted, now, 6)
}

func (repository *PostgresRepository) ExportSnapshotV7(ctx context.Context, trusted TrustedIdentity, now time.Time) (DataExport, error) {
	return repository.exportSnapshot(ctx, trusted, now, 7)
}

func (repository *PostgresRepository) ExportSnapshotV8(ctx context.Context, trusted TrustedIdentity, now time.Time) (DataExport, error) {
	return repository.exportSnapshot(ctx, trusted, now, 8)
}

func (repository *PostgresRepository) ExportSnapshotV9(ctx context.Context, trusted TrustedIdentity, now time.Time) (DataExport, error) {
	return repository.exportSnapshot(ctx, trusted, now, 9)
}

func (repository *PostgresRepository) ExportSnapshotV10(ctx context.Context, trusted TrustedIdentity, now time.Time) (DataExport, error) {
	return repository.exportSnapshot(ctx, trusted, now, 10)
}

func (repository *PostgresRepository) exportSnapshot(ctx context.Context, trusted TrustedIdentity, now time.Time, version int) (DataExport, error) {
	// Profile, sessions, consent withdrawals and their history come from one
	// committed snapshot, with authorization checked inside that same snapshot.
	tx, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return DataExport{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	account, session, err := loadPrincipalSession(ctx, tx, trusted.Session)
	if errors.Is(err, pgx.ErrNoRows) {
		return DataExport{}, ErrSessionInvalid
	}
	if err != nil {
		return DataExport{}, err
	}
	if session.RevokedAt != nil || !now.Before(session.RefreshExpires) {
		return DataExport{}, ErrSessionInvalid
	}
	if account.DisabledAt != nil || account.ID != trusted.Subject || account.TenantID != trusted.TenantID || session.TenantID != trusted.TenantID || session.Country != trusted.Country {
		return DataExport{}, ErrForbidden
	}
	var deletionDue bool
	if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM identity.account_deletion_requests WHERE identity_id=$1 AND status='SCHEDULED' AND effective_at<=clock_timestamp())`, account.ID).Scan(&deletionDue); err != nil {
		return DataExport{}, err
	}
	if deletionDue {
		return DataExport{}, ErrForbidden
	}
	value := newDataExport(account, session, now)
	if version == 10 {
		value = newDataExportV10(account, session, now)
	} else if version == 9 {
		value = newDataExportV9(account, session, now)
	} else if version == 8 {
		value = newDataExportV8(account, session, now)
	} else if version == 7 {
		value = newDataExportV7(account, session, now)
	} else if version == 6 {
		value = newDataExportV6(account, session, now)
	} else if version == 5 {
		value = newDataExportV5(account, session, now)
	} else if version == 2 {
		value = newDataExportV2(account, session, now)
	} else if version == 3 {
		value = newDataExportV3(account, session, now)
	} else if version == 4 {
		value = newDataExportV4(account, session, now)
	}
	rows, err := tx.Query(ctx, `SELECT id,device_reference,country,authenticated_at,last_seen_at,refresh_expires_at,revoked_at FROM identity.sessions WHERE identity_id=$1 AND tenant_id=$2 ORDER BY authenticated_at DESC,id LIMIT $3`, account.ID, account.TenantID, maxExportRecords+1)
	if err != nil {
		return DataExport{}, err
	}
	for rows.Next() {
		var item SessionView
		if err = rows.Scan(&item.ID, &item.DeviceReference, &item.Country, &item.AuthenticatedAt, &item.LastSeenAt, &item.ExpiresAt, &item.RevokedAt); err != nil {
			rows.Close()
			return DataExport{}, err
		}
		item.Current = item.ID == session.ID
		value.Sessions = append(value.Sessions, item)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return DataExport{}, err
	}
	rows, err = tx.Query(ctx, `SELECT e.evidence_id,e.purpose,e.granted,e.policy_version,e.recorded_at,e.version,e.country FROM identity.consent_evidence e JOIN identity.identities i ON i.id=e.identity_id WHERE e.identity_id=$1 AND i.tenant_id=$2 ORDER BY e.purpose,e.version LIMIT $3`, account.ID, account.TenantID, maxExportRecords+1)
	if err != nil {
		return DataExport{}, err
	}
	for rows.Next() {
		var item ExportConsent
		if err = rows.Scan(&item.EvidenceID, &item.Purpose, &item.Granted, &item.PolicyVersion, &item.RecordedAt, &item.Version, &item.Country); err != nil {
			rows.Close()
			return DataExport{}, err
		}
		if item.Country != nil {
			item.Consent.Country = *item.Country
		}
		value.ConsentHistory = append(value.ConsentHistory, item)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return DataExport{}, err
	}
	if version >= 2 {
		rows, err = tx.Query(ctx, `SELECT s.country,s.revision,s.contact_count,s.policy_version,s.expires_at FROM identity.contact_snapshots s JOIN identity.identities i ON i.id=s.identity_id WHERE s.identity_id=$1 AND i.tenant_id=$2 ORDER BY s.country LIMIT $3`, account.ID, account.TenantID, maxExportRecords+1)
		if err != nil {
			return DataExport{}, err
		}
		for rows.Next() {
			var item ExportContactSnapshot
			if err = rows.Scan(&item.Country, &item.Revision, &item.ContactCount, &item.PolicyVersion, &item.ExpiresAt); err != nil {
				rows.Close()
				return DataExport{}, err
			}
			*value.ContactSnapshots = append(*value.ContactSnapshots, item)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return DataExport{}, err
		}
	}
	if version >= 3 {
		rows, err = tx.Query(ctx, `SELECT d.id,d.status,d.reason,d.requested_at,d.effective_at FROM identity.account_deletion_requests d JOIN identity.identities i ON i.id=d.identity_id WHERE d.identity_id=$1 AND i.tenant_id=$2 ORDER BY d.requested_at,d.id LIMIT $3`, account.ID, account.TenantID, maxExportRecords+1)
		if err != nil {
			return DataExport{}, err
		}
		for rows.Next() {
			var item ExportDeletionRequest
			if err = rows.Scan(&item.ID, &item.Status, &item.Reason, &item.RequestedAt, &item.EffectiveAt); err != nil {
				rows.Close()
				return DataExport{}, err
			}
			*value.DeletionHistory = append(*value.DeletionHistory, item)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return DataExport{}, err
		}
	}
	if value.OccupationReferences != nil {
		rows, err = tx.Query(ctx, `SELECT country,occupation,revision,updated_at FROM identity.profile_occupations WHERE identity_id=$1 AND tenant_id=$2 ORDER BY country LIMIT $3`, account.ID, account.TenantID, maxExportRecords+1)
		if err != nil {
			return DataExport{}, err
		}
		for rows.Next() {
			var item OccupationSelection
			var raw []byte
			if err = rows.Scan(&item.Country, &raw, &item.Revision, &item.UpdatedAt); err != nil {
				rows.Close()
				return DataExport{}, err
			}
			if raw != nil {
				if err = json.Unmarshal(raw, &item.Occupation); err != nil {
					rows.Close()
					return DataExport{}, err
				}
			}
			*value.OccupationReferences = append(*value.OccupationReferences, item)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return DataExport{}, err
		}
	}
	if value.VendorApplications != nil {
		rows, err = tx.Query(ctx, `SELECT country,revision,status,business_name,business_type,contact_name,created_at,updated_at FROM supply.privacy_export_vendor_applications($1,$2,$3,$4) LIMIT $5`, account.TenantID, account.ID, session.ID, session.Country, maxExportRecords+1)
		if err != nil {
			return DataExport{}, err
		}
		for rows.Next() {
			var item ExportVendorApplication
			if err = rows.Scan(&item.Country, &item.Revision, &item.Status, &item.BusinessName, &item.BusinessType, &item.ContactName, &item.CreatedAt, &item.UpdatedAt); err != nil {
				rows.Close()
				return DataExport{}, err
			}
			*value.VendorApplications = append(*value.VendorApplications, item)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return DataExport{}, err
		}
	}
	if value.RiderProfiles != nil {
		rows, err = tx.Query(ctx, `SELECT country,revision,status,full_name,vehicle_type,vehicle_number,zones,created_at,updated_at FROM fulfillment.privacy_export_rider_profiles($1,$2,$3,$4) LIMIT $5`, account.TenantID, account.ID, session.ID, session.Country, maxExportRecords+1)
		if err != nil {
			return DataExport{}, err
		}
		for rows.Next() {
			var item ExportRiderProfile
			if err = rows.Scan(&item.Country, &item.Revision, &item.Status, &item.FullName, &item.VehicleType, &item.VehicleNumber, &item.Zones, &item.CreatedAt, &item.UpdatedAt); err != nil {
				rows.Close()
				return DataExport{}, err
			}
			*value.RiderProfiles = append(*value.RiderProfiles, item)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return DataExport{}, err
		}
	}
	if value.CustomerAddresses != nil {
		rows, err = tx.Query(ctx, `SELECT id::text,country,label,line1,line2,postal_code,locality,
		 latitude,longitude,serviceable,is_default,active,revision,geography_area_id,
		 created_at,updated_at FROM commerce.privacy_export_customer_addresses($1,$2,$3,$4,$5)`,
			account.TenantID, account.ID, session.ID, session.Country, maxExportRecords+1)
		if err != nil {
			return DataExport{}, err
		}
		for rows.Next() {
			var item ExportCustomerAddress
			if err = rows.Scan(&item.ID, &item.Country, &item.Label, &item.Line1, &item.Line2,
				&item.PostalCode, &item.Locality, &item.Latitude, &item.Longitude,
				&item.Serviceable, &item.Default, &item.Active, &item.Revision,
				&item.GeographyAreaID, &item.CreatedAt, &item.UpdatedAt); err != nil {
				rows.Close()
				return DataExport{}, err
			}
			*value.CustomerAddresses = append(*value.CustomerAddresses, item)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return DataExport{}, err
		}
	}
	if value.SocialPosts != nil {
		rows, err = tx.Query(ctx, `SELECT id::text,country,revision,body,hashtags,status,created_at,updated_at
		 FROM social.privacy_export_own_posts($1,$2,$3,$4,$5)`,
			account.TenantID, account.ID, session.ID, session.Country, maxExportRecords+1)
		if err != nil {
			return DataExport{}, err
		}
		for rows.Next() {
			var item ExportSocialPost
			if err = rows.Scan(&item.ID, &item.Country, &item.Revision, &item.Body,
				&item.Hashtags, &item.Status, &item.CreatedAt, &item.UpdatedAt); err != nil {
				rows.Close()
				return DataExport{}, err
			}
			*value.SocialPosts = append(*value.SocialPosts, item)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return DataExport{}, err
		}
	}
	if value.SocialProfiles != nil {
		rows, err = tx.Query(ctx, `SELECT country,handle,display_name,bio,private,verified,created_at,updated_at
		 FROM social.privacy_export_own_profile($1,$2,$3,$4)`,
			account.TenantID, account.ID, session.ID, session.Country)
		if err != nil {
			return DataExport{}, err
		}
		for rows.Next() {
			var item ExportSocialProfile
			if err = rows.Scan(&item.Country, &item.Handle, &item.DisplayName,
				&item.Bio, &item.Private, &item.Verified,
				&item.CreatedAt, &item.UpdatedAt); err != nil {
				rows.Close()
				return DataExport{}, err
			}
			*value.SocialProfiles = append(*value.SocialProfiles, item)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return DataExport{}, err
		}
	}
	if value.SocialComments != nil {
		rows, err = tx.Query(ctx, `SELECT id,country,body,status,created_at
		 FROM social.privacy_export_own_comments($1,$2,$3,$4,$5)`,
			account.TenantID, account.ID, session.ID, session.Country, maxExportRecords+1)
		if err != nil {
			return DataExport{}, err
		}
		for rows.Next() {
			var item ExportSocialComment
			if err = rows.Scan(&item.ID, &item.Country, &item.Body, &item.Status, &item.CreatedAt); err != nil {
				rows.Close()
				return DataExport{}, err
			}
			*value.SocialComments = append(*value.SocialComments, item)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return DataExport{}, err
		}
	}
	if value.SocialSentMessages != nil {
		rows, err = tx.Query(ctx, `SELECT id,country,body,status,created_at
		 FROM social.privacy_export_own_sent_messages($1,$2,$3,$4,$5)`,
			account.TenantID, account.ID, session.ID, session.Country, maxExportRecords+1)
		if err != nil {
			return DataExport{}, err
		}
		for rows.Next() {
			var item ExportSocialSentMessage
			if err = rows.Scan(&item.ID, &item.Country, &item.Body, &item.Status, &item.CreatedAt); err != nil {
				rows.Close()
				return DataExport{}, err
			}
			*value.SocialSentMessages = append(*value.SocialSentMessages, item)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return DataExport{}, err
		}
	}
	if value.SocialEphemeralCaptions != nil {
		rows, err = tx.Query(ctx, `SELECT id,country,kind,caption,status,highlighted,expires_at,created_at
		 FROM social.privacy_export_own_ephemeral_captions($1,$2,$3,$4,$5)`,
			account.TenantID, account.ID, session.ID, session.Country, maxExportRecords+1)
		if err != nil {
			return DataExport{}, err
		}
		for rows.Next() {
			var item ExportSocialEphemeralCaption
			if err = rows.Scan(&item.ID, &item.Country, &item.Kind, &item.Caption,
				&item.Status, &item.Highlighted, &item.ExpiresAt, &item.CreatedAt); err != nil {
				rows.Close()
				return DataExport{}, err
			}
			*value.SocialEphemeralCaptions = append(*value.SocialEphemeralCaptions, item)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return DataExport{}, err
		}
	}
	if value.SocialCollections != nil {
		rows, err = tx.Query(ctx, `SELECT id,country,name,created_at,updated_at
		 FROM social.privacy_export_own_collections($1,$2,$3,$4,$5)`,
			account.TenantID, account.ID, session.ID, session.Country, maxExportRecords+1)
		if err != nil {
			return DataExport{}, err
		}
		for rows.Next() {
			var item ExportSocialCollection
			if err = rows.Scan(&item.ID, &item.Country, &item.Name, &item.CreatedAt, &item.UpdatedAt); err != nil {
				rows.Close()
				return DataExport{}, err
			}
			*value.SocialCollections = append(*value.SocialCollections, item)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return DataExport{}, err
		}
	}
	if err = finishDataExport(&value); err != nil {
		return DataExport{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return DataExport{}, err
	}
	return value, nil
}
