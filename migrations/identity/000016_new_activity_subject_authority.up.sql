SET ROLE planext4u_identity_owner;
-- Prospective authorization only. Existing operational and historical money
-- functions retain their original contract; no identities or orders are changed.
CREATE FUNCTION identity.participant_can_start_activity(tenant text,region text,subject text)
RETURNS boolean LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
 SELECT COALESCE(region~'^[A-Z]{2}$',false)
 AND identity.participant_is_operational(tenant,region,subject)
 AND EXISTS(SELECT 1 FROM identity.identities i WHERE i.id=subject AND i.tenant_id=tenant AND i.disabled_at IS NULL
 AND NOT EXISTS(SELECT 1 FROM identity.account_deletion_requests d WHERE d.identity_id=i.id
 AND(d.status='COMPLETED' OR(d.status='SCHEDULED' AND d.effective_at<=clock_timestamp()))))
$$;
REVOKE ALL ON FUNCTION identity.participant_can_start_activity(text,text,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION identity.participant_can_start_activity(text,text,text)
TO planext4u_admin_runtime,planext4u_commerce_runtime,planext4u_supply_runtime,planext4u_food_runtime,planext4u_booking_runtime,planext4u_fulfillment_runtime,planext4u_transaction_runtime;
COMMENT ON FUNCTION identity.participant_can_start_activity(text,text,text) IS 'Boolean prospective activity admission only; never substitutes for original earned-payment or payout-source authority.';
RESET ROLE;
