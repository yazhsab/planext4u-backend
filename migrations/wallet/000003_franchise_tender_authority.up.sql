SET ROLE planext4u_wallet_owner;
CREATE VIEW wallet.franchise_debit_receipts AS
SELECT d.id,d.tenant_id,d.country,d.customer_identity_id,d.source_reference,-d.delta_points AS points,
 count(*) OVER(PARTITION BY d.tenant_id,d.country,d.customer_identity_id,d.source_reference) AS debit_count,
 NOT EXISTS(SELECT 1 FROM wallet.ledger_entries r WHERE r.reverses_entry_id=d.id) AS unreversed
FROM wallet.ledger_entries d WHERE d.entry_type='DEBIT' AND d.delta_points<0;
GRANT USAGE ON SCHEMA wallet TO planext4u_admin_runtime,planext4u_booking_runtime;
GRANT SELECT ON wallet.franchise_debit_receipts TO planext4u_admin_runtime,planext4u_booking_runtime;
RESET ROLE;
