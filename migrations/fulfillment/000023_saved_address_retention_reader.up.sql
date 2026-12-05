SET ROLE planext4u_fulfillment_owner;

CREATE INDEX saved_address_route_customer ON fulfillment.qcommerce_task_routes
    (tenant_id,country,(routing_snapshot->>'customer_id'));
CREATE INDEX saved_address_route_destination ON fulfillment.qcommerce_task_routes
    (tenant_id,country,(routing_snapshot #>> '{destination,address_id}'));

CREATE FUNCTION fulfillment.saved_address_routing_retained(p_tenant uuid,p_country text,p_subject uuid,p_addresses uuid[])
RETURNS boolean LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT cardinality(p_addresses)>1000
    OR EXISTS (SELECT 1 FROM fulfillment.qcommerce_task_routes
        WHERE tenant_id=p_tenant AND country=p_country AND routing_snapshot->>'customer_id'=p_subject::text)
    OR EXISTS (SELECT 1 FROM fulfillment.qcommerce_task_routes
        WHERE tenant_id=p_tenant AND country=p_country AND routing_snapshot #>> '{destination,address_id}'=ANY(p_addresses::text[]));
$$;
REVOKE ALL ON FUNCTION fulfillment.saved_address_routing_retained(uuid,text,uuid,uuid[]) FROM PUBLIC;
GRANT USAGE ON SCHEMA fulfillment TO planext4u_commerce_owner;
GRANT EXECUTE ON FUNCTION fulfillment.saved_address_routing_retained(uuid,text,uuid,uuid[]) TO planext4u_commerce_owner;
RESET ROLE;
