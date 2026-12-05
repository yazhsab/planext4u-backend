package booking

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/commercialgeo"
)

var ErrServiceLocationUnavailable = errors.New("verified service location authority unavailable")

type ServiceLocation struct {
	AddressID  string `json:"address_id"`
	Label      string `json:"label"`
	Locality   string `json:"locality"`
	PostalCode string `json:"postal_code"`
}

type ServiceLocationPage struct {
	Required   bool              `json:"required"`
	Items      []ServiceLocation `json:"items"`
	NextCursor string            `json:"next_cursor,omitempty"`
}

func (s *PostgresService) ServiceLocations(ctx context.Context, scope Scope, cursor string) (ServiceLocationPage, error) {
	result := ServiceLocationPage{Required: s.discovery != nil, Items: []ServiceLocation{}}
	if !postgresBookingScope(scope) || cursor != "" && !postgresUUID(cursor) {
		return result, ErrInvalidRequest
	}
	if s.discovery == nil {
		return result, nil
	}
	page, err := s.discovery.DiscoveryViewerLocations(ctx, geoScope(scope), cursor, 50)
	if serviceLocationDenied(err) {
		return result, ErrAddressRequired
	}
	if err != nil {
		return result, errors.Join(ErrServiceLocationUnavailable, err)
	}
	result.NextCursor = page.NextCursor
	for _, location := range page.Items {
		result.Items = append(result.Items, ServiceLocation{AddressID: location.AddressID, Label: location.Label, Locality: location.Locality, PostalCode: location.PostalCode})
	}
	return result, nil
}

func (s *PostgresService) EnableVerifiedServiceLocation(ctx context.Context) error {
	if err := s.serviceLocationReady(ctx); err != nil {
		return err
	}
	authority, err := commercialgeo.NewService(s.pool, s.clock)
	if err != nil {
		return err
	}
	s.discovery = authority
	return nil
}

func (s *PostgresService) serviceLocationReady(ctx context.Context) error {
	var ready bool
	err := s.pool.QueryRow(ctx, `SELECT
		has_schema_privilege('configuration','USAGE') AND has_schema_privilege('commerce','USAGE')
		AND has_schema_privilege('supply','USAGE') AND has_schema_privilege('identity','USAGE')
		AND has_column_privilege('booking.slot_holds','viewer_location_fingerprint','SELECT')
		AND has_column_privilege('booking.slot_holds','viewer_location_fingerprint','INSERT')
		AND has_table_privilege('configuration.geography_nodes','SELECT')
		AND has_table_privilege('configuration.geography_postal_codes','SELECT')
		AND has_table_privilege('configuration.vendor_geographic_reach','SELECT')
		AND has_table_privilege('configuration.delivery_geographic_locations','SELECT')
		AND has_table_privilege('configuration.classified_city_geography','SELECT')
		AND has_table_privilege('commerce.geographic_address_authority','SELECT')
		AND has_table_privilege('supply.geographic_vendor_authority','SELECT')
		AND has_table_privilege('identity.geographic_subject_authority','SELECT')
		AND has_table_privilege('identity.classified_business_authority','SELECT')
		AND has_function_privilege('identity.participant_is_operational(text,text,text)','EXECUTE')
		AND has_function_privilege('identity.classified_subject_is_active(text,text,text)','EXECUTE')
		AND has_function_privilege('commerce.saved_address_erased(uuid,text,uuid)','EXECUTE')`).Scan(&ready)
	if err != nil || !ready {
		return errors.Join(ErrServiceLocationUnavailable, err)
	}
	return nil
}

type serviceLocationRead struct {
	query     bookingQuerier
	tx        pgx.Tx
	viewer    commercialgeo.DiscoveryViewerLocation
	providers map[string]bool
}

func (s *PostgresService) beginServiceLocationRead(ctx context.Context, scope Scope, addressID, postal string) (*serviceLocationRead, error) {
	read := &serviceLocationRead{query: s.pool}
	if s.discovery == nil {
		if addressID != "" {
			return nil, ErrServiceLocationUnavailable
		}
		return read, nil
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, errors.Join(ErrServiceLocationUnavailable, err)
	}
	read.query, read.tx = tx, tx
	read.viewer, err = s.verifyServiceLocation(ctx, tx, scope, addressID, postal)
	if err != nil {
		read.close(ctx)
		return nil, err
	}
	read.providers = make(map[string]bool)
	return read, nil
}

func (read *serviceLocationRead) close(ctx context.Context) {
	if read.tx != nil {
		_ = read.tx.Rollback(ctx)
	}
}

func (read *serviceLocationRead) allows(ctx context.Context, s *PostgresService, scope Scope, providerID string) (bool, error) {
	if read.tx == nil {
		return true, nil
	}
	if allowed, checked := read.providers[providerID]; checked {
		return allowed, nil
	}
	_, err := s.serviceReach(ctx, read.tx, scope, providerID, read.viewer.AddressID)
	if err != nil && !errors.Is(err, ErrOfferingNotFound) {
		return false, err
	}
	read.providers[providerID] = err == nil
	return err == nil, nil
}

func geoScope(scope Scope) commercialgeo.Scope {
	return commercialgeo.Scope{TenantID: scope.TenantID, Country: scope.Country, CustomerID: scope.CustomerID}
}

func (s *PostgresService) verifyServiceLocation(ctx context.Context, tx pgx.Tx, scope Scope, addressID, postal string) (commercialgeo.DiscoveryViewerLocation, error) {
	if !postgresUUID(addressID) {
		return commercialgeo.DiscoveryViewerLocation{}, ErrAddressRequired
	}
	viewer, err := s.discovery.VerifyDiscoveryViewerInTransaction(ctx, tx, geoScope(scope), addressID)
	if serviceLocationDenied(err) {
		return viewer, ErrAddressRequired
	}
	if err != nil {
		return viewer, errors.Join(ErrServiceLocationUnavailable, err)
	}
	if postal != "" && !strings.EqualFold(viewer.PostalCode, strings.TrimSpace(postal)) {
		return viewer, ErrAddressRequired
	}
	var erased bool
	if err = tx.QueryRow(ctx, `SELECT commerce.saved_address_erased($1,$2,$3)`, scope.TenantID, scope.Country, scope.CustomerID).Scan(&erased); err != nil {
		return viewer, errors.Join(ErrServiceLocationUnavailable, err)
	}
	if erased {
		return viewer, ErrAddressRequired
	}
	return viewer, nil
}

func (s *PostgresService) serviceReach(ctx context.Context, tx pgx.Tx, scope Scope, providerID, addressID string) (string, error) {
	decision, err := s.discovery.ResolveDiscoveryInTransaction(ctx, tx, geoScope(scope), providerID, addressID)
	if serviceLocationDenied(err) {
		return "", ErrOfferingNotFound
	}
	if err != nil {
		return "", fmt.Errorf("resolve service reach: %w", errors.Join(ErrServiceLocationUnavailable, err))
	}
	return decision.Fingerprint, nil
}

func serviceLocationDenied(err error) bool {
	return errors.Is(err, commercialgeo.ErrIncomplete) || errors.Is(err, commercialgeo.ErrInvalid) ||
		errors.Is(err, commercialgeo.ErrConflict) || errors.Is(err, commercialgeo.ErrIneligible)
}

func lockServiceOfferZone(ctx context.Context, tx pgx.Tx, scope Scope, offeringID, providerID, postal string) error {
	var id string
	err := tx.QueryRow(ctx, `SELECT o.id::text FROM booking.offerings o
		JOIN booking.service_zones z ON z.offering_id=o.id AND upper(z.postal_code)=upper($5)
		WHERE o.id=$1 AND o.tenant_id=$2 AND o.country=$3 AND o.provider_id=$4 AND o.active
		FOR SHARE OF o,z`, offeringID, scope.TenantID, scope.Country, providerID, postal).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrOfferingNotFound
	}
	return err
}

// Recheck the exact location of a hold under the same lock as the durable
// booking authorization. Prior purchase intents already carry frozen terms.
func (s *PostgresService) authorizeHeldLocation(ctx context.Context, tx pgx.Tx, scope Scope, addressID, postal, providerID, heldFingerprint string) (string, error) {
	if s.discovery == nil {
		if heldFingerprint != "" {
			return "", ErrServiceLocationUnavailable
		}
		return "", nil
	}
	viewer, err := s.verifyServiceLocation(ctx, tx, scope, addressID, postal)
	if err != nil {
		return "", err
	}
	if viewer.AuthorityFingerprint != heldFingerprint {
		return "", ErrAddressRequired
	}
	return s.serviceReach(ctx, tx, scope, providerID, addressID)
}
