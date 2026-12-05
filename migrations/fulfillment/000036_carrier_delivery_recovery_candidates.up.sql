SET ROLE planext4u_fulfillment_owner;

CREATE INDEX carrier_product_binding_generation_scan ON fulfillment.carrier_product_bindings
    (tenant_id,country,authority_id,generation_id,id);

-- An opaque binding cursor advances through the exact generation, even
-- across missing or no-longer-current delivery evidence. The owner still
-- revalidates each candidate under locks before acknowledging.
CREATE FUNCTION fulfillment.carrier_delivery_recovery_candidates(
    p_tenant uuid,p_country text,p_authority text,p_generation uuid,p_after uuid,p_limit integer
) RETURNS TABLE(binding_id uuid,customer_identity_id uuid,vendor_identity_id uuid,order_id uuid,shipment_id uuid,
    event_id text,source_revision bigint)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
        OR (p_limit BETWEEN 1 AND 50) IS NOT TRUE
        OR p_after IS NOT DISTINCT FROM '00000000-0000-0000-0000-000000000000'::uuid
    THEN RETURN; END IF;
    IF NOT fulfillment.carrier_product_generation_active(p_tenant,p_country,p_authority,p_generation) THEN
        RAISE insufficient_privilege USING MESSAGE='carrier generation is not available';
    END IF;
    IF p_after IS NOT NULL AND NOT EXISTS (SELECT 1 FROM fulfillment.carrier_product_bindings b
        WHERE (b.id,b.tenant_id,b.country,b.authority_id,b.generation_id)=(p_after,p_tenant,p_country,p_authority,p_generation))
    THEN RAISE invalid_parameter_value USING MESSAGE='carrier recovery cursor is outside the current generation'; END IF;

    RETURN QUERY WITH page AS MATERIALIZED (
        SELECT b.id,b.customer_identity_id,b.vendor_identity_id,b.order_id,b.shipment_id,b.ordering_revision,b.bound_at
        FROM fulfillment.carrier_product_bindings b
        WHERE (b.tenant_id,b.country,b.authority_id,b.generation_id)=(p_tenant,p_country,p_authority,p_generation)
            AND b.id>COALESCE(p_after,'00000000-0000-0000-0000-000000000000'::uuid)
        ORDER BY b.id LIMIT p_limit+1
    )
    SELECT p.id,CASE WHEN a.binding_id IS NOT NULL THEN p.customer_identity_id END,
        CASE WHEN a.binding_id IS NOT NULL THEN p.vendor_identity_id END,
        CASE WHEN a.binding_id IS NOT NULL THEN p.order_id END,CASE WHEN a.binding_id IS NOT NULL THEN p.shipment_id END,
        CASE WHEN a.binding_id IS NOT NULL THEN latest.event_id END,CASE WHEN a.binding_id IS NOT NULL THEN p.ordering_revision END
    FROM page p
    LEFT JOIN fulfillment.carrier_product_binding_authorizations w ON w.binding_id=p.id AND w.authorized_at=p.bound_at
    LEFT JOIN LATERAL (SELECT e.stage,e.sequence,e.event_id FROM fulfillment.carrier_product_events e
        WHERE e.binding_id=p.id ORDER BY e.sequence DESC LIMIT 1) latest ON latest.stage='DELIVERED'
    LEFT JOIN fulfillment.carrier_signed_delivery_attestations a ON (a.binding_id,a.event_sequence)=(w.binding_id,latest.sequence)
    ORDER BY p.id;
END $$;
REVOKE ALL ON FUNCTION fulfillment.carrier_delivery_recovery_candidates(uuid,text,text,uuid,uuid,integer) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION fulfillment.carrier_delivery_recovery_candidates(uuid,text,text,uuid,uuid,integer)
    TO planext4u_ordering_owner;
RESET ROLE;
