SET ROLE planext4u_fulfillment_owner;
DROP INDEX fulfillment.franchise_source_batch;
DROP TABLE fulfillment.franchise_payout_anomalies;
DROP TABLE fulfillment.franchise_payout_receipts;
DROP TABLE fulfillment.franchise_payout_commands;
DROP TABLE fulfillment.franchise_payouts;
RESET ROLE;
