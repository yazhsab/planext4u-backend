SET ROLE planext4u_booking_owner;
CREATE VIEW booking.settlement_sources AS SELECT b.id,b.tenant_id,b.country,b.customer_identity_id,
 i.authorized_terms,i.progress,
 jsonb_build_object('provider_id',b.provider_id,'offering',b.offering_snapshot,
 'price',jsonb_build_object('amount_minor',b.price_minor,'currency',b.currency),'amount',jsonb_build_object('amount_minor',b.amount_due_minor,'currency',b.currency),
 'payment_id',b.payment_id,'payment_method',b.payment_snapshot->>'method') AS purchased_source
 FROM booking.bookings b LEFT JOIN booking.creation_intents i ON i.id=b.id AND i.tenant_id=b.tenant_id AND i.country=b.country AND i.customer_identity_id=b.customer_identity_id
 WHERE b.status='COMPLETED';
GRANT SELECT ON booking.settlement_sources TO planext4u_fulfillment_runtime,planext4u_admin_runtime;
RESET ROLE;
