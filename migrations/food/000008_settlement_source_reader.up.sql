SET ROLE planext4u_food_owner;
GRANT USAGE ON SCHEMA food TO planext4u_fulfillment_runtime;
GRANT SELECT ON food.franchise_revenue_sources TO planext4u_fulfillment_runtime;
RESET ROLE;
