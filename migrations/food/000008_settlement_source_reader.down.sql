SET ROLE planext4u_food_owner;
REVOKE SELECT ON food.franchise_revenue_sources FROM planext4u_fulfillment_runtime;
RESET ROLE;
