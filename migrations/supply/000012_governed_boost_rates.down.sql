SET ROLE planext4u_supply_owner;
DROP FUNCTION supply.vendor_boost_rate_head(uuid,text,text,integer);
DROP FUNCTION supply.vendor_boost_rate_governance_ready();
DROP FUNCTION supply.publish_approved_vendor_boost_rate(uuid,text,uuid,text,uuid,uuid);
RESET ROLE;
