SET ROLE planext4u_commerce_owner;
SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));

-- The existing write fences serialize exact UUIDs. Separately fence ambiguous
-- payloads so a reader can prove absence of both kinds in the same transaction.
CREATE FUNCTION commerce.protect_terminal_delivery_photo_ambiguity()
RETURNS trigger LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    malformed constant uuid[]:=ARRAY['00000000-0000-0000-0000-000000000000'::uuid];
    before_payload jsonb;
    after_payload jsonb;
BEGIN
    IF TG_OP<>'INSERT' THEN before_payload:=OLD.response_payload; END IF;
    IF TG_OP<>'DELETE' THEN after_payload:=NEW.response_payload; END IF;
    IF (commerce.private_delivery_photo_replay_locators(before_payload) @> malformed
        OR commerce.private_delivery_photo_replay_locators(after_payload) @> malformed)
        AND NOT pg_try_advisory_xact_lock(hashtextextended('media-terminal-delivery-photo-ambiguous:commerce',0)) THEN
        RAISE serialization_failure USING MESSAGE='ambiguous delivery photo history is busy';
    END IF;
    IF TG_OP='DELETE' THEN RETURN OLD; END IF;
    RETURN NEW;
END $$;

REVOKE ALL ON FUNCTION commerce.protect_terminal_delivery_photo_ambiguity() FROM PUBLIC;
CREATE TRIGGER terminal_delivery_photo_ambiguity_fence BEFORE INSERT OR UPDATE OR DELETE ON commerce.checkout_commands
    FOR EACH ROW EXECUTE FUNCTION commerce.protect_terminal_delivery_photo_ambiguity();
ALTER TABLE commerce.checkout_commands ENABLE ALWAYS TRIGGER terminal_delivery_photo_ambiguity_fence;

CREATE FUNCTION commerce.terminal_delivery_photo_unreferenced(p_asset uuid)
RETURNS boolean LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    malformed constant uuid:='00000000-0000-0000-0000-000000000000';
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
        OR (p_asset<>malformed) IS NOT TRUE
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature-schema',0))
        OR commerce.unused_delivery_photo_fences_ready() IS NOT TRUE
        OR (SELECT count(*) FROM pg_trigger t WHERE t.tgenabled='A' AND NOT t.tgisinternal
            AND t.tgfoid='commerce.protect_terminal_delivery_photo_ambiguity()'::regprocedure
            AND t.tgname='terminal_delivery_photo_ambiguity_fence'
            AND t.tgrelid IN ('commerce.checkout_commands'::regclass))<>1
        OR NOT pg_try_advisory_xact_lock(hashtextextended('media-private-delivery-signature:'||p_asset::text,0))
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-terminal-delivery-photo-ambiguous:commerce',0)) THEN
        RETURN false;
    END IF;

    RETURN NOT EXISTS (
        SELECT 1 FROM commerce.checkout_commands
        WHERE commerce.private_delivery_photo_replay_locators(response_payload) @> ARRAY[p_asset]
           OR commerce.private_delivery_photo_replay_locators(response_payload) @> ARRAY[malformed]
    );
END $$;

REVOKE ALL ON FUNCTION commerce.terminal_delivery_photo_unreferenced(uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION commerce.terminal_delivery_photo_unreferenced(uuid) TO planext4u_media_owner;
RESET ROLE;
