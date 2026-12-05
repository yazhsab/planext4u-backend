SET ROLE planext4u_wallet_owner;
DROP TRIGGER a_retained_source_scope ON wallet.cash_topup_intents;
DROP TRIGGER a_retained_source_scope ON wallet.cash_accounts;
DROP TRIGGER a_retained_source_scope ON wallet.cash_commands;
DROP TRIGGER a_retained_source_scope ON wallet.cash_ledger_entries;
DROP TRIGGER a_retained_source_scope ON wallet.ledger_entries;
DROP FUNCTION wallet.lock_retained_source_scope();
DROP VIEW wallet.retained_cash_receipts,wallet.retained_point_receipts;
RESET ROLE;
