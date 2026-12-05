SET ROLE planext4u_wallet_owner;
GRANT USAGE ON SCHEMA wallet TO planext4u_fulfillment_runtime;
GRANT SELECT ON wallet.franchise_debit_receipts,wallet.cash_debit_receipts,wallet.cash_finance_accounts,wallet.cash_funding_requirements TO planext4u_fulfillment_runtime;
RESET ROLE;
