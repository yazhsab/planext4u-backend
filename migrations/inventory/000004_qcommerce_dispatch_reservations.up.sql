SET ROLE planext4u_inventory_owner;
CREATE VIEW inventory.qcommerce_dispatch_reservations AS SELECT r.id,r.tenant_id,r.country,r.order_reference,r.state,s.facility_id,
 COALESCE((SELECT jsonb_agg(jsonb_build_object('variant_id',l.variant_id,'quantity',l.quantity,'restocked_quantity',l.restocked_quantity) ORDER BY l.variant_id) FROM inventory.reservation_lines l WHERE l.reservation_id=r.id),'[]'::jsonb) AS lines
 FROM inventory.reservations r JOIN inventory.facility_reservation_sources s ON s.reservation_id=r.id AND s.tenant_id=r.tenant_id AND s.country=r.country;
GRANT USAGE ON SCHEMA inventory TO planext4u_fulfillment_runtime;
GRANT SELECT ON inventory.qcommerce_dispatch_reservations TO planext4u_fulfillment_runtime;
RESET ROLE;
