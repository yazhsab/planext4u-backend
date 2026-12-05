SET ROLE planext4u_configuration_owner;
LOCK TABLE configuration.advertising_cash_receipts,configuration.advertising_cash_adjustments,
    configuration.advertising_cash_nettings IN ACCESS EXCLUSIVE MODE;
DO $$ BEGIN
    IF EXISTS(SELECT FROM configuration.advertising_cash_nettings)
        OR EXISTS(SELECT FROM configuration.advertising_cash_receipts WHERE netting_evidence_sha256 IS NOT NULL)
    THEN RAISE check_violation USING MESSAGE='advertising netting history requires roll-forward repair'; END IF;
END $$;
CREATE OR REPLACE VIEW configuration.advertising_geographic_status AS
SELECT r.change_id AS original_change_id,r.tenant_id,r.country_code,r.provider,r.currency,r.amount_minor AS original_minor,
    b.remaining_minor,root.source_id,root.registered_at,COALESCE(h.revision,0) AS revision,h.change_id,
    a.claims,a.evidence_sha256,a.recorded_at,
    COALESCE((a.claims->>'net_amount_minor')::numeric=b.remaining_minor,false) AS cash_current
FROM configuration.advertising_cash_receipts r
JOIN configuration.advertising_geographic_roots root ON root.original_change_id=r.change_id
JOIN configuration.advertising_cash_receipt_balances b ON b.original_change_id=r.change_id
LEFT JOIN configuration.advertising_geographic_heads h ON h.original_change_id=r.change_id
LEFT JOIN configuration.advertising_geographic_allocations a ON a.change_id=h.change_id;
DROP TRIGGER advertising_cash_netting_atomic ON configuration.advertising_cash_receipts;
DROP TRIGGER advertising_cash_credit_scope ON configuration.advertising_cash_receipts;
DROP FUNCTION configuration.require_advertising_cash_netting_evidence();
DROP FUNCTION configuration.lock_advertising_cash_credit_scope();
DROP VIEW configuration.advertising_cash_accounting_balances;
DROP TABLE configuration.advertising_cash_netting_deductions;
DROP TABLE configuration.advertising_cash_nettings;
DROP FUNCTION configuration.publish_advertising_cash_netting();
DROP FUNCTION configuration.validate_advertising_cash_netting();
ALTER TABLE configuration.advertising_cash_receipts DROP COLUMN netting_evidence_sha256;
RESET ROLE;
