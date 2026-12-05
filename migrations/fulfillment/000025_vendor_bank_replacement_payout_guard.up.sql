SET ROLE planext4u_fulfillment_owner;

CREATE INDEX settlement_vendor_destination_holds ON fulfillment.settlement_payout_transfers(tenant_id,country,account_identity_id)
 WHERE application_role='VENDOR' AND (status NOT IN ('PAID','FAILED','CANCELLED') OR requires_reconciliation);

-- The caller holds the tenant lifecycle and scoped settlement account locks.
-- The existing payout admission, claim, receipt and submit paths share these
-- locks. Only the boolean decision leaves the fulfillment schema.
CREATE FUNCTION fulfillment.vendor_bank_replacement_is_idle(p_tenant uuid,p_country text,p_vendor uuid)
RETURNS boolean LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT p_country='IN'
      AND NOT EXISTS (
        SELECT 1 FROM fulfillment.settlement_payout_transfers t
        WHERE t.tenant_id=p_tenant AND t.country=p_country AND t.account_identity_id=p_vendor
          AND t.application_role='VENDOR'
          AND (t.status NOT IN ('PAID','FAILED','CANCELLED') OR t.requires_reconciliation)
      )
      AND NOT EXISTS (
        SELECT 1 FROM fulfillment.payouts p
        WHERE p.tenant_id=p_tenant AND p.country=p_country AND p.account_identity_id=p_vendor
          AND p.status<>'CANCELLED'
          AND NOT EXISTS (SELECT 1 FROM fulfillment.settlement_payout_transfers t WHERE t.payout_id=p.id)
      )
$$;
REVOKE ALL ON FUNCTION fulfillment.vendor_bank_replacement_is_idle(uuid,text,uuid) FROM PUBLIC;
GRANT USAGE ON SCHEMA fulfillment TO planext4u_supply_owner;
GRANT EXECUTE ON FUNCTION fulfillment.vendor_bank_replacement_is_idle(uuid,text,uuid) TO planext4u_supply_owner;
RESET ROLE;
