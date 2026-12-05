SET ROLE planext4u_booking_owner;
DROP FUNCTION booking.saved_address_closed_history_fingerprint(uuid,text,uuid,uuid[]);
DROP FUNCTION booking.saved_address_settled_booking_tender(uuid,text,uuid,uuid);
ALTER FUNCTION booking.saved_address_settled_booking_tender_v17(uuid,text,uuid,uuid)
    RENAME TO saved_address_settled_booking_tender;
ALTER FUNCTION booking.saved_address_closed_history_fingerprint_v17(uuid,text,uuid,uuid[])
    RENAME TO saved_address_closed_history_fingerprint;
GRANT EXECUTE ON FUNCTION booking.saved_address_closed_history_fingerprint(uuid,text,uuid,uuid[]) TO planext4u_commerce_owner;
RESET ROLE;
