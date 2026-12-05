package localverticals

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/classifiedgeo"
	"github.com/yazhsab/planext4u-backend/internal/commercialgeo"
	"github.com/yazhsab/planext4u-backend/internal/media"
)

func classifiedSourceLocks(ctx context.Context, tx pgx.Tx, tenant string) error {
	for _, scope := range []string{"organization:", "commercialgeo:"} {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended($1,0))`, scope+tenant); err != nil {
			return err
		}
	}
	return nil
}

func (s *PostgresService) classifiedCurrentTime(ctx context.Context, q localQuerier) (time.Time, error) {
	var now time.Time
	if err := q.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return time.Time{}, err
	}
	if configured := s.Now(); configured.After(now) {
		now = configured
	}
	return now.UTC(), nil
}

func classifiedSubjectCurrent(ctx context.Context, q localQuerier, tenant, country, subject string) error {
	var active bool
	if err := q.QueryRow(ctx, `SELECT identity.classified_subject_is_active($1,$2,$3)`, tenant, country, subject).Scan(&active); err != nil {
		return err
	}
	if !active {
		return ErrNotFound
	}
	return nil
}

// An unavailable business capability must not reopen the legacy known-ID path.
// Only the already-applied personal-geography source grants are needed here.
func classifiedLegacyBusinessGuard(ctx context.Context, q localQuerier, actor Actor, owner, prior string) error {
	if actor.Subject == owner {
		return nil
	}
	kind, err := classifiedPublisherAuthority(ctx, q, actor.TenantID, actor.Country, owner, prior)
	if errors.Is(err, ErrForbidden) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if kind == "VENDOR" {
		return ErrNotFound
	}
	return nil
}

// classifiedDiscoveryRead holds all source locks while deciding a response. The
// returned private proof is only used for post-provider revalidation, never JSON.
func (s *PostgresService) classifiedDiscoveryRead(ctx context.Context, actor Actor, id, address string) (ClassifiedListing, string, time.Time, error) {
	if !postgresLocalActor(actor) || !classifiedReader(actor) || !localUUID(id) || address != "" && (!localUUID(address) || !customer(actor)) {
		return ClassifiedListing{}, "", time.Time{}, ErrNotFound
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadOnly})
	if err != nil {
		return ClassifiedListing{}, "", time.Time{}, err
	}
	defer tx.Rollback(ctx)
	if err = classifiedSourceLocks(ctx, tx, actor.TenantID); err != nil {
		return ClassifiedListing{}, "", time.Time{}, err
	}
	value, proof, deadline, err := s.classifiedDiscoveryInTransaction(ctx, tx, actor, id, address, false)
	if err != nil {
		return ClassifiedListing{}, "", time.Time{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return ClassifiedListing{}, "", time.Time{}, err
	}
	return value, proof, deadline, nil
}

// The caller holds organization/commercialgeo locks before any command or
// listing-row lock. Report replay may acknowledge its own pending-review result
// while still rechecking the current audience before returning any content.
func (s *PostgresService) classifiedDiscoveryInTransaction(ctx context.Context, tx pgx.Tx, actor Actor, id, address string, reportReplay bool) (ClassifiedListing, string, time.Time, error) {
	if !postgresLocalActor(actor) || !classifiedReader(actor) || !localUUID(id) || address != "" && (!localUUID(address) || !customer(actor)) {
		return ClassifiedListing{}, "", time.Time{}, ErrNotFound
	}
	value, err := loadClassified(ctx, tx, actor.TenantID, actor.Country, id, false)
	if errors.Is(err, pgx.ErrNoRows) {
		return ClassifiedListing{}, "", time.Time{}, ErrNotFound
	}
	if err != nil {
		return ClassifiedListing{}, "", time.Time{}, err
	}
	now, err := s.classifiedCurrentTime(ctx, tx)
	if err != nil {
		return ClassifiedListing{}, "", time.Time{}, err
	}
	deadline := now.Add(time.Minute)
	decisionProof := "OWNER"
	if actor.Subject != value.OwnerID {
		if value.Status != "PUBLISHED" && !(reportReplay && value.Status == "PENDING_REVIEW") || !now.Before(value.ExpiresAt) || value.registeredCityID == "" {
			return ClassifiedListing{}, "", time.Time{}, ErrNotFound
		}
		kind, err := classifiedPublisherAuthority(ctx, tx, actor.TenantID, actor.Country, value.OwnerID, value.PublisherKind)
		if errors.Is(err, ErrForbidden) {
			return ClassifiedListing{}, "", time.Time{}, ErrNotFound
		}
		if err != nil {
			return ClassifiedListing{}, "", time.Time{}, err
		}
		if err = classifiedSubjectCurrent(ctx, tx, actor.TenantID, actor.Country, value.OwnerID); err != nil {
			return ClassifiedListing{}, "", time.Time{}, err
		}
		value.PublisherKind = kind
		location, err := classifiedgeo.Resolve(ctx, tx, actor.TenantID, actor.Country, value.registeredCityID, value.registeredNeighborhoodID)
		if errors.Is(err, classifiedgeo.ErrUnavailable) && value.registeredNeighborhoodID != "" {
			location, err = classifiedgeo.Resolve(ctx, tx, actor.TenantID, actor.Country, value.registeredCityID, "")
		}
		if errors.Is(err, classifiedgeo.ErrInvalid) || errors.Is(err, classifiedgeo.ErrUnavailable) {
			return ClassifiedListing{}, "", time.Time{}, ErrNotFound
		}
		if err != nil {
			return ClassifiedListing{}, "", time.Time{}, err
		}
		value.Location, value.GeographyStatus = &location, "REGISTERED"
		decisionProof = digest(location)
		if kind == "VENDOR" {
			if address == "" || !customer(actor) {
				return ClassifiedListing{}, "", time.Time{}, ErrNotFound
			}
			geo, _ := commercialgeo.NewService(s.pool, s.clock)
			decision, err := geo.ResolveDiscoveryInTransaction(ctx, tx, commercialgeo.Scope{TenantID: actor.TenantID, Country: actor.Country, CustomerID: actor.Subject}, value.OwnerID, address)
			if visibilityIneligible(err) {
				return ClassifiedListing{}, "", time.Time{}, ErrNotFound
			}
			if err != nil {
				return ClassifiedListing{}, "", time.Time{}, err
			}
			if decision.Vendor.CityID != value.registeredCityID {
				return ClassifiedListing{}, "", time.Time{}, ErrNotFound
			}
			value.VendorTier, decisionProof = decision.Vendor.Tier, decision.Fingerprint
			for _, until := range []time.Time{decision.Vendor.ValidUntil, decision.Delivery.ValidUntil} {
				if until.Before(deadline) {
					deadline = until
				}
			}
		}
		if value.ExpiresAt.Before(deadline) {
			deadline = value.ExpiresAt
		}
	}
	value = presentClassified(actor, s.currentClassifiedPlan(ctx, tx, value))
	proof := digest(struct {
		ID, Owner, Kind, Decision string
		Revision                  int64
		Assets                    []string
		Expiry                    time.Time
	}{value.ID, value.OwnerID, value.PublisherKind, decisionProof, value.Revision, value.MediaAssetIDs, value.ExpiresAt})
	return value, proof, deadline, nil
}

func (s *PostgresService) ClassifiedAt(actor Actor, id, address string) (ClassifiedListing, error) {
	if !s.classifiedVendorDiscovery.Load() {
		if address != "" {
			return ClassifiedListing{}, ErrGeographyUnavailable
		}
		return s.Classified(actor, id)
	}
	ctx, cancel := context.WithTimeout(context.Background(), localVerticalOperationTimeout)
	defer cancel()
	value, _, _, err := s.classifiedDiscoveryRead(ctx, actor, id, address)
	return value, err
}

func (s *PostgresService) RevealContactAt(actor Actor, id string, request ContactRequest, address string) (ClassifiedListing, error) {
	if !s.classifiedVendorDiscovery.Load() {
		if address != "" {
			return ClassifiedListing{}, ErrGeographyUnavailable
		}
		return s.RevealContact(actor, id, request)
	}
	channel := strings.ToUpper(strings.TrimSpace(request.Channel))
	if !customer(actor) || !request.Consent || !map[string]bool{"PHONE": true, "WHATSAPP": true}[channel] {
		return ClassifiedListing{}, ErrForbidden
	}
	ctx, cancel := context.WithTimeout(context.Background(), localVerticalOperationTimeout)
	defer cancel()
	value, _, _, err := s.classifiedDiscoveryRead(ctx, actor, id, address)
	if err != nil {
		return ClassifiedListing{}, err
	}
	if value.OwnerID == actor.Subject || channel == "WHATSAPP" && !value.WhatsAppEnabled {
		return ClassifiedListing{}, ErrForbidden
	}
	plain, err := s.decryptContact(value.encryptedContact, value.ID)
	if err != nil {
		return ClassifiedListing{}, err
	}
	value.ContactRevealed = string(plain)
	return value, nil
}

func (s *PostgresService) ResolveClassifiedMediaAt(actor Actor, listingID, assetID, address string) (media.PrivatePresentation, error) {
	if !s.classifiedVendorDiscovery.Load() {
		if address != "" {
			return media.PrivatePresentation{}, ErrGeographyUnavailable
		}
		return s.ResolveClassifiedMedia(actor, listingID, assetID)
	}
	ctx, cancel := context.WithTimeout(context.Background(), localVerticalOperationTimeout)
	defer cancel()
	value, proof, deadline, err := s.classifiedDiscoveryRead(ctx, actor, listingID, address)
	if err != nil {
		return media.PrivatePresentation{}, err
	}
	bound := false
	for _, id := range value.MediaAssetIDs {
		bound = bound || id == assetID
	}
	if !bound || !localUUID(assetID) {
		return media.PrivatePresentation{}, ErrNotFound
	}
	if s.privateReadResolver == nil {
		return media.PrivatePresentation{}, media.ErrDependency
	}
	// The owner connection and source locks have been released before either
	// independent media call. Discard its result if authority changes in flight.
	if err = media.ValidatePrivateReference(ctx, s.mediaValidator, actor.TenantID, actor.Country, value.OwnerID, assetID, media.PurposeClassifiedImage); err != nil {
		return media.PrivatePresentation{}, err
	}
	_, validated, _, err := s.classifiedDiscoveryRead(ctx, actor, listingID, address)
	if err != nil {
		return media.PrivatePresentation{}, err
	}
	if validated != proof {
		return media.PrivatePresentation{}, ErrNotFound
	}
	presentation, err := s.privateReadResolver.ResolvePrivateRead(ctx, media.PrivateReadClaims{TenantID: actor.TenantID, Country: actor.Country, RequesterID: actor.Subject, OwnerID: value.OwnerID, AssetID: assetID, Purpose: media.PurposeClassifiedImage, ListingID: listingID, ExpiresAt: deadline.Unix()})
	if err != nil {
		return media.PrivatePresentation{}, err
	}
	_, current, currentDeadline, err := s.classifiedDiscoveryRead(ctx, actor, listingID, address)
	if err != nil {
		return media.PrivatePresentation{}, err
	}
	now := s.Now()
	if actual := time.Now().UTC(); actual.After(now) {
		now = actual
	}
	if current != proof || presentation.AssetID != assetID || !presentation.ExpiresAt.After(now) || presentation.ExpiresAt.Unix() > deadline.Unix() || presentation.ExpiresAt.After(currentDeadline) {
		return media.PrivatePresentation{}, ErrNotFound
	}
	return presentation, nil
}
