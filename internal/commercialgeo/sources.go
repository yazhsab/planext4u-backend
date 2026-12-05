package commercialgeo

import (
	"context"

	"github.com/jackc/pgx/v5"
)

type VendorSource struct {
	VendorID            string `json:"vendor_id"`
	ApplicationRevision int64  `json:"application_revision"`
}
type DeliverySource struct {
	AddressID       string `json:"address_id"`
	CustomerID      string `json:"customer_id"`
	AddressRevision int64  `json:"address_revision"`
	PostalCode      string `json:"postal_code"`
	Locality        string `json:"locality"`
}

// LookupVendorSource exposes only current eligible administrative source terms.
func (s *Service) LookupVendorSource(ctx context.Context, tenant, country, vendorID string) (VendorSource, error) {
	if ctx == nil || !scopeOK(tenant, country) || !id(vendorID) {
		return VendorSource{}, ErrInvalid
	}
	tx, e := s.pool.Begin(ctx)
	if e != nil {
		return VendorSource{}, e
	}
	defer tx.Rollback(ctx)
	if e = locks(ctx, tx, tenant, false); e != nil {
		return VendorSource{}, e
	}
	rev, e := s.vendorAuthority(ctx, tx, tenant, country, vendorID)
	if e != nil {
		return VendorSource{}, e
	}
	return VendorSource{vendorID, rev}, tx.Commit(ctx)
}

// LookupDeliverySource omits private address lines and unverified coordinates.
func (s *Service) LookupDeliverySource(ctx context.Context, tenant, country, addressID string) (DeliverySource, error) {
	if ctx == nil || !scopeOK(tenant, country) || !id(addressID) {
		return DeliverySource{}, ErrInvalid
	}
	tx, e := s.pool.Begin(ctx)
	if e != nil {
		return DeliverySource{}, e
	}
	defer tx.Rollback(ctx)
	if e = locks(ctx, tx, tenant, false); e != nil {
		return DeliverySource{}, e
	}
	v := DeliverySource{AddressID: addressID}
	e = tx.QueryRow(ctx, `SELECT customer_identity_id::text,revision,postal_code,locality FROM commerce.geographic_address_authority WHERE tenant_id=$1 AND country=$2 AND id=$3 AND active AND serviceable`, tenant, country, addressID).Scan(&v.CustomerID, &v.AddressRevision, &v.PostalCode, &v.Locality)
	if e == pgx.ErrNoRows {
		return DeliverySource{}, ErrIncomplete
	}
	if e != nil {
		return DeliverySource{}, e
	}
	if e = s.active(ctx, tx, tenant, country, v.CustomerID, "CUSTOMER"); e != nil {
		return DeliverySource{}, e
	}
	v.PostalCode = postal(v.PostalCode)
	return v, tx.Commit(ctx)
}
