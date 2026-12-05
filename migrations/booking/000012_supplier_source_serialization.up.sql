SET ROLE planext4u_booking_owner;
CREATE FUNCTION booking.lock_supplier_source_mutation() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 PERFORM pg_advisory_xact_lock(hashtextextended('supplier-source:'||OLD.tenant_id::text||':'||OLD.country||':BOOKING:'||OLD.id::text,0));
 IF TG_OP='DELETE' THEN RETURN OLD;END IF;RETURN NEW;
END $$;
CREATE TRIGGER supplier_source_mutation BEFORE UPDATE OR DELETE ON booking.bookings FOR EACH ROW EXECUTE FUNCTION booking.lock_supplier_source_mutation();
RESET ROLE;
