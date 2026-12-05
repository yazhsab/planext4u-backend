SET ROLE planext4u_food_owner;
CREATE VIEW food.settlement_sources AS SELECT o.id,o.tenant_id,o.country,o.customer_identity_id,
 i.authorized_terms,i.progress,
 jsonb_build_object('restaurant_id',o.restaurant_id,'lines',o.lines,'subtotal',jsonb_build_object('amount_minor',o.subtotal_minor,'currency',o.currency),
 'delivery_fee',jsonb_build_object('amount_minor',o.delivery_fee_minor,'currency',o.currency),'tax',jsonb_build_object('amount_minor',o.tax_minor,'currency',o.currency),
 'total',jsonb_build_object('amount_minor',o.total_minor,'currency',o.currency),'payment_id',o.payment_reference,'payment_method',o.payment_method,'pricing_version',o.pricing_version) AS purchased_source
 FROM food.orders o LEFT JOIN food.place_intents i ON i.id=o.id AND i.tenant_id=o.tenant_id AND i.country=o.country AND i.customer_identity_id=o.customer_identity_id
 WHERE o.status='DELIVERED';
GRANT SELECT ON food.settlement_sources TO planext4u_fulfillment_runtime,planext4u_admin_runtime;
RESET ROLE;
