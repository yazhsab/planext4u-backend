SET ROLE planext4u_supply_owner;

LOCK TABLE supply.boost_placement_rate_cards IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF EXISTS (SELECT FROM supply.boost_placement_rate_cards) THEN
        RAISE EXCEPTION 'boost rate card history requires a forward migration' USING ERRCODE='23514';
    END IF;
END
$$;

DROP FUNCTION supply.quote_vendor_boost_placement(uuid,text,uuid,uuid,bigint,text);
DROP TABLE supply.boost_placement_rate_cards;
DROP FUNCTION supply.guard_boost_placement_rate_card();

RESET ROLE;
