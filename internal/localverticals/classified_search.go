package localverticals

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/commercialgeo"
	"strings"
	"time"
)

func (s *PostgresService) browseRegisteredClassifieds(actor Actor, f ClassifiedSearch) (ClassifiedPage, error) {
	encoded := f.Cursor
	if s.classifiedVendorDiscovery.Load() {
		encoded = ""
	}
	limit, cursor, err := listingPageBounds(f.Limit, encoded)
	if !postgresLocalActor(actor) || !classifiedReader(actor) {
		return ClassifiedPage{}, ErrForbidden
	}
	if err != nil || !validClassifiedSearch(f) {
		return ClassifiedPage{}, ErrInvalidRequest
	}
	kind := strings.ToUpper(f.GeographyKind)
	if kind == "" {
		if f.GeographyID != "" {
			return ClassifiedPage{}, ErrInvalidRequest
		}
		kind = "NATIONAL"
	}
	if !map[string]bool{"NATIONAL": true, "ZONE": true, "STATE": true, "DISTRICT": true, "CITY": true, "NEIGHBORHOOD": true}[kind] {
		return ClassifiedPage{}, ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(context.Background(), localVerticalOperationTimeout)
	defer cancel()
	if f.ViewerAddressID != "" && (!localUUID(f.ViewerAddressID) || !customer(actor)) {
		return ClassifiedPage{}, ErrInvalidRequest
	}
	if f.ViewerAddressID != "" && !s.classifiedVendorDiscovery.Load() {
		return ClassifiedPage{}, ErrGeographyUnavailable
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadOnly})
	if err != nil {
		return ClassifiedPage{}, err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended($1,0))`, "organization:"+actor.TenantID); err != nil {
		return ClassifiedPage{}, err
	}
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended($1,0))`, "commercialgeo:"+actor.TenantID); err != nil {
		return ClassifiedPage{}, err
	}
	geo, _ := commercialgeo.NewService(s.pool, s.clock)
	viewer := commercialgeo.Scope{TenantID: actor.TenantID, Country: actor.Country, CustomerID: actor.Subject}
	viewerAuthority := ""
	if f.ViewerAddressID != "" {
		var location commercialgeo.DiscoveryViewerLocation
		if location, err = geo.VerifyDiscoveryViewerInTransaction(ctx, tx, viewer, f.ViewerAddressID); err != nil {
			if visibilityIneligible(err) {
				return ClassifiedPage{}, ErrInvalidRequest
			}
			return ClassifiedPage{}, err
		}
		viewerAuthority = location.AuthorityFingerprint
	}
	if s.classifiedVendorDiscovery.Load() {
		cursor, err = s.classifiedSearchCursor(actor, f, viewerAuthority)
		if err != nil {
			return ClassifiedPage{}, err
		}
	}
	var option string
	err = tx.QueryRow(ctx, `SELECT id FROM configuration.classified_geography_options WHERE tenant_id=$1 AND country=$2 AND kind=$3 AND(id=$4 OR($3='NATIONAL' AND $4='')) LIMIT 1`, actor.TenantID, actor.Country, kind, f.GeographyID).Scan(&option)
	if errors.Is(err, pgx.ErrNoRows) {
		return ClassifiedPage{}, ErrInvalidRequest
	}
	if err != nil {
		return ClassifiedPage{}, err
	}
	scopeID := option
	if kind == "ZONE" {
		scopeID = strings.TrimPrefix(option, "ZONE:")
	}
	now, err := s.classifiedCurrentTime(ctx, tx)
	if err != nil {
		return ClassifiedPage{}, err
	}
	present, featured, updated, lastID := cursor != nil, 0, time.Unix(0, 0).UTC(), ""
	if cursor != nil {
		if cursor.Featured {
			featured = 1
		}
		updated, lastID = time.Unix(0, cursor.Updated).UTC(), cursor.ID
	}
	const feature = `(COALESCE(featured_until>$6,false) AND EXISTS(SELECT 1 FROM local_verticals.plan_purchase_sessions p WHERE p.id=classified_listings.plan_session_id AND p.status='VERIFIED' AND p.payment_status IN('CAPTURED','RECONCILED') AND p.verified_until>$6 AND p.updated_at>$6::timestamptz-interval '5 minutes'))`
	visibility := `(NOT ` + classifiedBusiness + ` AND $22::text='' AND $23::text<>'')`
	publisherCurrent := ""
	if s.classifiedVendorDiscovery.Load() {
		visibility = `(NOT ` + classifiedBusiness + ` OR($22<>'' AND ` + classifiedVendorCandidates + `))`
		publisherCurrent = ` AND identity.classified_subject_is_active(classified_listings.tenant_id::text,classified_listings.country::text,classified_listings.owner_identity_id::text) `
	}
	query := classifiedSelect + ` WHERE tenant_id=$1 AND country=$2 AND status='PUBLISHED' AND expires_at>$6
 AND EXISTS(SELECT 1 FROM identity.geographic_subject_authority owner WHERE owner.tenant_id=classified_listings.tenant_id::text AND owner.id=classified_listings.owner_identity_id::text AND owner.disabled_at IS NULL AND(owner.is_customer OR owner.is_vendor))
 AND identity.participant_is_operational(classified_listings.tenant_id::text,classified_listings.country::text,classified_listings.owner_identity_id::text)
 ` + publisherCurrent + ` AND ` + visibility + `
 AND($3='' OR title ILIKE '%'||$3||'%' OR description ILIKE '%'||$3||'%') AND($4='' OR category=upper($4)) AND($5='' OR locality ILIKE '%'||$5||'%')
 AND EXISTS(SELECT 1 FROM configuration.classified_city_geography g WHERE g.tenant_id=classified_listings.tenant_id AND g.country=classified_listings.country AND g.city_id=classified_listings.registered_city_id
 AND CASE $12 WHEN 'NATIONAL' THEN g.country_id::text=$13 WHEN 'ZONE' THEN g.zone_code=$13 WHEN 'STATE' THEN g.state_id::text=$13 WHEN 'DISTRICT' THEN g.district_id::text=$13 WHEN 'CITY' THEN g.city_id::text=$13 WHEN 'NEIGHBORHOOD' THEN classified_listings.registered_neighborhood_id::text=$13 AND EXISTS(SELECT 1 FROM configuration.geography_areas a WHERE a.tenant_id=g.tenant_id AND a.country=g.country AND a.id=classified_listings.registered_neighborhood_id AND a.parent_geography_id=g.city_id AND a.kind='NEIGHBORHOOD' AND a.active) ELSE false END)
 AND($14='' OR job_profile->>'employment_type'=$14) AND($15='' OR job_profile->>'work_mode'=$15) AND($21='' OR job_profile->>'salary_period'=$21)
 AND($16::bigint=0 OR COALESCE(job_profile->>'salary_max_minor','0')::bigint>=$16) AND($17::bigint=0 OR(COALESCE(job_profile->>'salary_max_minor','0')::bigint>0 AND COALESCE(job_profile->>'salary_min_minor','0')::bigint<=$17))
 AND($18::integer=0 OR COALESCE(matrimony_profile->>'age_years','0')::integer>=$18) AND($19::integer=0 OR COALESCE(matrimony_profile->>'age_years','0')::integer<=$19) AND($20='' OR matrimony_profile->>'gender'=$20)
 AND(NOT $7 OR CASE WHEN ` + feature + ` THEN 1 ELSE 0 END<$8 OR(CASE WHEN ` + feature + ` THEN 1 ELSE 0 END=$8 AND(updated_at<$9 OR(updated_at=$9 AND id::text<$10))))
 ORDER BY ` + feature + ` DESC,updated_at DESC,id DESC LIMIT $11`
	page := ClassifiedPage{Items: []ClassifiedListing{}}
	ownerKinds := map[string]string{}
	decisions := map[string]commercialgeo.Decision{}
	checked := map[string]bool{}
	var last ClassifiedListing
	scanned := 0
	for scanned < 1000 {
		batch := 100
		if 1000-scanned < batch {
			batch = 1000 - scanned
		}
		rows, err := tx.Query(ctx, query, actor.TenantID, actor.Country, strings.TrimSpace(f.Query), strings.TrimSpace(f.Category), strings.TrimSpace(f.Locality), now, present, featured, updated, lastID, batch, kind, scopeID, f.EmploymentType, f.WorkMode, f.MinSalaryMinor, f.MaxSalaryMinor, f.MinimumAge, f.MaximumAge, f.Gender, f.SalaryPeriod, f.ViewerAddressID, actor.Subject)
		if err != nil {
			return ClassifiedPage{}, err
		}
		values, err := scanClassifieds(rows, actor)
		if err != nil {
			return ClassifiedPage{}, err
		}
		for _, value := range values {
			if len(page.Items) == limit {
				page.NextCursor, err = s.nextClassifiedSearchCursor(actor, f, viewerAuthority, last, now)
				if err != nil {
					return ClassifiedPage{}, err
				}
				return page, tx.Commit(ctx)
			}
			value = s.currentClassifiedPlan(ctx, tx, value)
			scanned++
			last = value
			publisher, known := ownerKinds[value.OwnerID]
			if !known {
				publisher, err = classifiedPublisherAuthority(ctx, tx, actor.TenantID, actor.Country, value.OwnerID, value.PublisherKind)
				if errors.Is(err, ErrForbidden) {
					ownerKinds[value.OwnerID] = ""
					continue
				}
				if err != nil {
					return ClassifiedPage{}, err
				}
				ownerKinds[value.OwnerID] = publisher
			}
			if publisher == "" {
				continue
			}
			value.PublisherKind = publisher
			if publisher == "VENDOR" {
				if f.ViewerAddressID == "" {
					continue
				}
				if !checked[value.OwnerID] {
					checked[value.OwnerID] = true
					decision, err := geo.ResolveDiscoveryInTransaction(ctx, tx, viewer, value.OwnerID, f.ViewerAddressID)
					if err != nil && !visibilityIneligible(err) {
						return ClassifiedPage{}, err
					}
					if err == nil {
						decisions[value.OwnerID] = decision
					}
				}
				decision, eligible := decisions[value.OwnerID]
				if !eligible || decision.Vendor.CityID != value.registeredCityID {
					continue
				}
				value.VendorTier = decision.Vendor.Tier
			}
			page.Items = append(page.Items, value)
		}
		if len(values) < batch {
			return page, tx.Commit(ctx)
		}
		present, updated, lastID = true, last.UpdatedAt, last.ID
		featured = 0
		if classifiedFeatured(last, now) {
			featured = 1
		}
	}
	if last.ID != "" {
		page.NextCursor, err = s.nextClassifiedSearchCursor(actor, f, viewerAuthority, last, now)
		if err != nil {
			return ClassifiedPage{}, err
		}
	}
	return page, tx.Commit(ctx)
}

func visibilityIneligible(err error) bool {
	return errors.Is(err, commercialgeo.ErrInvalid) || errors.Is(err, commercialgeo.ErrIncomplete) || errors.Is(err, commercialgeo.ErrConflict) || errors.Is(err, commercialgeo.ErrIneligible)
}
