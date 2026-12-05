package carrier

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ProviderGeneration is safe to configure in Transaction. It carries no
// callback key, proof material, or provider transport credential.
type ProviderGeneration struct {
	AuthorityID  string
	GenerationID string
	TenantID     string
	Country      string
}

type BinderConfig struct {
	Enabled                bool
	RequireCheckoutFunding bool
	Generations            []ProviderGeneration
}

type Binder struct {
	pool                   *pgxpool.Pool
	generations            map[authorityKey]ProviderGeneration
	requireCheckoutFunding bool
}

func NewBinder(config BinderConfig, pool *pgxpool.Pool) (*Binder, error) {
	if !config.Enabled {
		return &Binder{}, nil
	}
	if pool == nil || len(config.Generations) == 0 || len(config.Generations) > 32 {
		return nil, ErrUnavailable
	}
	generations := make(map[authorityKey]ProviderGeneration, len(config.Generations))
	for _, generation := range config.Generations {
		key := authorityKey{generation.AuthorityID, generation.GenerationID}
		if !referencePattern.MatchString(generation.AuthorityID) || !validUUID(generation.GenerationID) ||
			!validUUID(generation.TenantID) || !validCountry(generation.Country) || generations[key].AuthorityID != "" {
			return nil, ErrInvalid
		}
		generations[key] = generation
	}
	return &Binder{pool: pool, generations: generations, requireCheckoutFunding: config.RequireCheckoutFunding}, nil
}

func (b *Binder) Ready(ctx context.Context) error {
	if b.pool == nil {
		return nil
	}
	var available bool
	const probe = `SELECT COALESCE(
		has_function_privilege(to_regprocedure('fulfillment.bind_authorized_carrier_product(uuid,text,uuid,uuid,uuid,uuid,bigint,text,uuid,text)'),'EXECUTE')
		AND NOT has_table_privilege(to_regclass('fulfillment.carrier_product_binding_authorizations'),'SELECT,INSERT,UPDATE,DELETE,TRUNCATE')
		AND NOT has_table_privilege(to_regclass('fulfillment.carrier_product_authority_generations'),'SELECT,INSERT,UPDATE,DELETE,TRUNCATE'),false)`
	if err := b.pool.QueryRow(ctx, probe).Scan(&available); err != nil || !available {
		return ErrUnavailable
	}
	if b.requireCheckoutFunding {
		if err := b.pool.QueryRow(ctx, `SELECT fulfillment.carrier_checkout_funding_ready()`).Scan(&available); err != nil || !available {
			return ErrUnavailable
		}
	}
	return nil
}

// CarrierAuthorityActive reports the exact configured generation. Source owner
// functions separately verify the current database generation within each write.
func (b *Binder) CarrierAuthorityActive(authorityID, generationID, tenantID, country string) bool {
	if b == nil || b.pool == nil {
		return false
	}
	generation, ok := b.generations[authorityKey{authorityID, generationID}]
	return ok && generation.TenantID == tenantID && generation.Country == country
}

// BindForDelivery creates the provider binding and its independent receipt
// with a database-issued timestamp while the exact consignment is approved.
func (b *Binder) BindForDelivery(ctx context.Context, request CustodyRequest) (Status, error) {
	return b.bindForDelivery(ctx, b.pool, request)
}

// BindForDeliveryInTransaction holds the caller's vendor/source authorization
// until the independently authorized binding and timestamp are committed.
func (b *Binder) BindForDeliveryInTransaction(ctx context.Context, tx pgx.Tx, request CustodyRequest) (Status, error) {
	if tx == nil {
		return Status{}, ErrUnavailable
	}
	return b.bindForDelivery(ctx, tx, request)
}

func (b *Binder) bindForDelivery(ctx context.Context, source reader, request CustodyRequest) (Status, error) {
	if b.pool == nil {
		return Status{}, ErrDisabled
	}
	if !validScope(request.Scope) || request.ExpectedRevision < 1 || request.ExpectedRevision > maxExactInteger ||
		!referencePattern.MatchString(request.AuthorityID) || !validUUID(request.GenerationID) ||
		!referencePattern.MatchString(request.ConsignmentReference) {
		return Status{}, ErrInvalid
	}
	scope := request.Scope
	if !b.CarrierAuthorityActive(request.AuthorityID, request.GenerationID, scope.TenantID, scope.Country) {
		return Status{}, ErrUnauthorized
	}
	const bind = `SELECT binding_id::text,bound_at,replayed FROM fulfillment.bind_authorized_carrier_product($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`
	var id string
	var boundAt time.Time
	var replayed bool
	if err := source.QueryRow(ctx, bind, scope.TenantID, scope.Country, scope.CustomerID, scope.VendorID, scope.OrderID,
		shipmentArg(scope.ShipmentID), request.ExpectedRevision, request.AuthorityID, request.GenerationID, request.ConsignmentReference).
		Scan(&id, &boundAt, &replayed); err != nil {
		return Status{}, databaseError(err)
	}
	return Status{BindingID: id, State: StateBound, UpdatedAt: boundAt.UTC(), Replayed: replayed}, nil
}
