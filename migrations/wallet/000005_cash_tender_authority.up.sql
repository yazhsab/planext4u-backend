SET ROLE planext4u_wallet_owner;
CREATE VIEW wallet.cash_debit_receipts AS
 SELECT e.id,e.tenant_id,e.country,e.customer_identity_id,e.currency,e.source_kind,e.source_reference,
 -e.delta_minor AS amount_minor,e.created_at,
 NOT EXISTS(SELECT 1 FROM wallet.cash_ledger_entries r WHERE r.debit_entry_id=e.id AND r.entry_type='REFUND') AS unrefunded
 FROM wallet.cash_ledger_entries e WHERE e.entry_type='DEBIT';
CREATE VIEW wallet.cash_finance_accounts AS
 SELECT a.tenant_id,a.country,a.customer_identity_id,a.currency,a.balance_minor,
 COALESCE((SELECT sum(e.delta_minor) FROM wallet.cash_ledger_entries e WHERE e.tenant_id=a.tenant_id AND e.country=a.country AND e.customer_identity_id=a.customer_identity_id AND e.currency=a.currency),0) AS ledger_minor,
 COALESCE((SELECT sum(e.delta_minor) FROM wallet.cash_ledger_entries e WHERE e.tenant_id=a.tenant_id AND e.country=a.country AND e.customer_identity_id=a.customer_identity_id AND e.currency=a.currency AND e.entry_type IN ('FUNDING','FUNDING_REVERSAL')),0) AS funding_ledger_minor,
 COALESCE((SELECT sum(t.credited_minor-t.refunded_minor) FROM wallet.cash_topup_intents t WHERE t.tenant_id=a.tenant_id AND t.country=a.country AND t.customer_identity_id=a.customer_identity_id AND t.currency=a.currency AND t.credited_minor>0),0) AS funded_minor
 FROM wallet.cash_accounts a;
CREATE VIEW wallet.cash_funding_requirements AS
 SELECT id AS topup_id,tenant_id,country,customer_identity_id,currency,payment_id,payment_method,
 amount_minor,credited_minor,refunded_minor,expires_at,state
 FROM wallet.cash_topup_intents WHERE credited_minor>0;
GRANT SELECT ON wallet.cash_debit_receipts,wallet.cash_finance_accounts,wallet.cash_funding_requirements TO planext4u_admin_runtime;
RESET ROLE;
