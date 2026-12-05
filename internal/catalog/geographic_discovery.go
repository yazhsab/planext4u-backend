package catalog

import (
	"context"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/commercialgeo"
)

var (
	ErrDiscoveryUnavailable = errors.New("catalog geographic discovery unavailable")
	ErrLocationRequired     = errors.New("select a current saved catalog location")
)

type DiscoveryLocation struct {
	AddressID  string `json:"address_id"`
	Label      string `json:"label"`
	Locality   string `json:"locality"`
	PostalCode string `json:"postal_code"`
}

type DiscoveryLocationPage struct {
	Required   bool                `json:"required"`
	Items      []DiscoveryLocation `json:"items"`
	NextCursor string              `json:"next_cursor,omitempty"`
}

func (s *Service) Locations(ctx context.Context, scope commercialgeo.Scope, cursor string) (DiscoveryLocationPage, error) {
	result := DiscoveryLocationPage{Required: s.discovery != nil, Items: []DiscoveryLocation{}}
	if !postgresScope(scope.TenantID, scope.Country) || uuid.Validate(scope.CustomerID) != nil || (cursor != "" && uuid.Validate(cursor) != nil) {
		return result, ErrInvalidRequest
	}
	if s.discovery == nil {
		return result, nil
	}
	page, err := s.discovery.DiscoveryViewerLocations(ctx, scope, cursor, 50)
	if discoveryDenied(err) {
		return result, ErrLocationRequired
	}
	if err != nil {
		return result, errors.Join(ErrDiscoveryUnavailable, err)
	}
	result.NextCursor = page.NextCursor
	for _, location := range page.Items {
		result.Items = append(result.Items, DiscoveryLocation{AddressID: location.AddressID, Label: location.Label, Locality: location.Locality, PostalCode: location.PostalCode})
	}
	return result, nil
}

type catalogReader interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}

func (r *PostgresRepository) readQuery() catalogReader {
	if r.tx != nil {
		return r.tx
	}
	return r.pool
}

func (s *Service) EnableGeographicDiscovery(ctx context.Context) error {
	repository, ok := s.repository.(*PostgresRepository)
	if !ok {
		return ErrDiscoveryUnavailable
	}
	if err := repository.geographicReady(ctx); err != nil {
		return err
	}
	authority, err := commercialgeo.NewService(repository.pool, s.clock)
	if err != nil {
		return err
	}
	s.discovery = authority
	repository.geographic = true
	return nil
}

func (r *PostgresRepository) geographicReady(ctx context.Context) error {
	var ready bool
	err := r.pool.QueryRow(ctx, `SELECT
		has_table_privilege('catalog.items','SELECT') AND has_table_privilege('catalog.customer_questions','SELECT')
		AND has_table_privilege('catalog.customer_questions','INSERT')
		AND has_schema_privilege('configuration','USAGE') AND has_schema_privilege('commerce','USAGE')
		AND has_schema_privilege('identity','USAGE') AND has_schema_privilege('supply','USAGE')
		AND has_schema_privilege('booking','USAGE')
		AND has_table_privilege('configuration.geography_nodes','SELECT')
		AND has_table_privilege('configuration.geography_postal_codes','SELECT')
		AND has_table_privilege('configuration.vendor_geographic_reach','SELECT')
		AND has_table_privilege('configuration.delivery_geographic_locations','SELECT')
		AND has_table_privilege('configuration.classified_city_geography','SELECT')
		AND has_table_privilege('commerce.geographic_address_authority','SELECT')
		AND has_table_privilege('supply.geographic_vendor_authority','SELECT')
		AND has_table_privilege('identity.geographic_subject_authority','SELECT')
		AND has_table_privilege('identity.classified_business_authority','SELECT')
		AND has_table_privilege('booking.catalog_service_discovery','SELECT')
		AND has_function_privilege('identity.participant_is_operational(text,text,text)','EXECUTE')
		AND has_function_privilege('identity.classified_subject_is_active(text,text,text)','EXECUTE')
		AND has_function_privilege('commerce.saved_address_erased(uuid,text,uuid)','EXECUTE')`).Scan(&ready)
	if err != nil || !ready {
		return errors.Join(ErrDiscoveryUnavailable, err)
	}
	return nil
}

type geographicRepository struct {
	*PostgresRepository
	authority *commercialgeo.Service
	scope     commercialgeo.Scope
	location  commercialgeo.DiscoveryViewerLocation
	providers map[string]bool
}

// Each request has its own repository and cache. A shared catalog cache cannot
// restore products or service cards after current geographic authority fails.
func (s *Service) forViewer(ctx context.Context, scope commercialgeo.Scope, addressID string) (*Service, func(), error) {
	close := func() {}
	if s.discovery == nil {
		if addressID != "" {
			return nil, close, ErrDiscoveryUnavailable
		}
		return s, close, nil
	}
	base, ok := s.repository.(*PostgresRepository)
	if !ok || !postgresScope(scope.TenantID, scope.Country) {
		return nil, close, ErrDiscoveryUnavailable
	}
	repository := &geographicRepository{PostgresRepository: base, authority: s.discovery, scope: scope, providers: make(map[string]bool)}
	if addressID != "" {
		if uuid.Validate(scope.CustomerID) != nil || uuid.Validate(addressID) != nil {
			return nil, close, ErrLocationRequired
		}
		tx, err := base.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
		if err != nil {
			return nil, close, errors.Join(ErrDiscoveryUnavailable, err)
		}
		close = func() { _ = tx.Rollback(ctx) }
		repository.PostgresRepository = &PostgresRepository{pool: base.pool, tx: tx}
		repository.location, err = s.discovery.VerifyDiscoveryViewerInTransaction(ctx, tx, scope, addressID)
		if discoveryDenied(err) {
			close()
			return nil, func() {}, ErrLocationRequired
		}
		if err != nil {
			close()
			return nil, func() {}, errors.Join(ErrDiscoveryUnavailable, err)
		}
		var erased bool
		if err = tx.QueryRow(ctx, `SELECT commerce.saved_address_erased($1,$2,$3)`, scope.TenantID, scope.Country, scope.CustomerID).Scan(&erased); err != nil {
			close()
			return nil, func() {}, errors.Join(ErrDiscoveryUnavailable, err)
		}
		if erased {
			close()
			return nil, func() {}, ErrLocationRequired
		}
	}
	view, err := NewService(repository, s.zones, s.staleTTL, s.clock)
	if err != nil {
		close()
		return nil, func() {}, err
	}
	view.scopedDiscovery = true
	view.locationRequired = addressID == ""
	return view, close, nil
}

func discoveryDenied(err error) bool {
	return errors.Is(err, commercialgeo.ErrInvalid) || errors.Is(err, commercialgeo.ErrIncomplete) ||
		errors.Is(err, commercialgeo.ErrConflict) || errors.Is(err, commercialgeo.ErrIneligible)
}

func (r *geographicRepository) allows(ctx context.Context, vendor string) (bool, error) {
	if r.location.AddressID == "" || uuid.Validate(vendor) != nil {
		return false, nil
	}
	if allowed, found := r.providers[vendor]; found {
		return allowed, nil
	}
	_, err := r.authority.ResolveDiscoveryInTransaction(ctx, r.tx, r.scope, vendor, r.location.AddressID)
	if err != nil && !discoveryDenied(err) {
		return false, errors.Join(ErrDiscoveryUnavailable, err)
	}
	r.providers[vendor] = err == nil
	return err == nil, nil
}

func (r *geographicRepository) Items(ctx context.Context, tenant, country string) ([]Item, error) {
	if r.location.AddressID == "" {
		return []Item{}, nil
	}
	values, err := r.PostgresRepository.Items(ctx, tenant, country)
	if err != nil {
		return nil, errors.Join(ErrDiscoveryUnavailable, err)
	}
	visible := make([]Item, 0, len(values))
	ids := make(map[string]bool)
	for _, item := range values {
		allowed, err := r.allows(ctx, item.VendorID)
		if err != nil {
			return nil, err
		}
		if allowed {
			visible = append(visible, item)
			ids[item.ID] = true
		}
	}
	for i := range visible {
		related := []string{}
		for _, id := range visible[i].RelatedItemIDs {
			if ids[id] {
				related = append(related, id)
			}
		}
		visible[i].RelatedItemIDs = related
	}
	return visible, nil
}

func (r *geographicRepository) ServiceCollections(ctx context.Context, tenant, country, postal string) ([]ServiceCollection, error) {
	if r.location.AddressID == "" {
		return []ServiceCollection{}, nil
	}
	if postal != "" && !strings.EqualFold(postal, r.location.PostalCode) {
		return nil, ErrLocationRequired
	}
	values, err := r.PostgresRepository.ServiceCollections(ctx, tenant, country, r.location.PostalCode)
	if err != nil {
		return nil, errors.Join(ErrDiscoveryUnavailable, err)
	}
	ids := []string{}
	for _, collection := range values {
		for _, item := range collection.Items {
			if uuid.Validate(item.ServiceID) == nil {
				ids = append(ids, item.ServiceID)
			}
		}
	}
	rows, err := r.tx.Query(ctx, `SELECT DISTINCT id::text,provider_id::text FROM booking.catalog_service_discovery
		WHERE tenant_id=$1 AND country=$2 AND upper(postal_code)=$3 AND id=ANY($4::uuid[])`, tenant, country, r.location.PostalCode, ids)
	if err != nil {
		return nil, errors.Join(ErrDiscoveryUnavailable, err)
	}
	current := make(map[string]string)
	for rows.Next() {
		var id, provider string
		if err = rows.Scan(&id, &provider); err != nil {
			rows.Close()
			return nil, errors.Join(ErrDiscoveryUnavailable, err)
		}
		current[id] = provider
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, errors.Join(ErrDiscoveryUnavailable, err)
	}
	filtered := make([]ServiceCollection, 0, len(values))
	for i := range values {
		visible := []ServiceCollectionItem{}
		for _, item := range values[i].Items {
			if current[item.ServiceID] != item.ProviderID {
				continue
			}
			allowed, err := r.allows(ctx, item.ProviderID)
			if err != nil {
				return nil, err
			}
			if allowed {
				item.Serviceable = true
				visible = append(visible, item)
			}
		}
		values[i].Items = visible
		if len(visible) != 0 {
			filtered = append(filtered, values[i])
		}
	}
	return filtered, nil
}

func (r *geographicRepository) AddQuestion(ctx context.Context, tenant, country, itemID string, question Question) (Question, error) {
	value, err := r.PostgresRepository.AddQuestion(ctx, tenant, country, itemID, question)
	if err != nil && !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrQuestionLimit) && !errors.Is(err, ErrIdempotencyConflict) {
		return Question{}, errors.Join(ErrDiscoveryUnavailable, err)
	}
	return value, err
}
