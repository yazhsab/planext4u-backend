SET ROLE planext4u_supply_owner;
DROP FUNCTION supply.discover_vendor_boost_placements(uuid,text,uuid,uuid,bigint,text);
DROP INDEX supply.boost_placement_rate_discovery_idx;
RESET ROLE;
