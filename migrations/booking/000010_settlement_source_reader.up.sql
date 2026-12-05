SET ROLE planext4u_booking_owner;
GRANT USAGE ON SCHEMA booking TO planext4u_fulfillment_runtime;
GRANT SELECT ON booking.franchise_revenue_sources,booking.franchise_final_balance_receipts TO planext4u_fulfillment_runtime;
RESET ROLE;
