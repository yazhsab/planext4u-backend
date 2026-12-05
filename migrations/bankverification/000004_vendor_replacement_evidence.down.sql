SET ROLE planext4u_bankverification_owner;
DROP FUNCTION bankverification.lock_vendor_bank_replacement_evidence(uuid,text,uuid,text,text);
REVOKE USAGE ON SCHEMA bankverification FROM planext4u_supply_owner;
ALTER TABLE bankverification.sessions
  DROP CONSTRAINT vendor_replacement_evidence_shape,
  DROP COLUMN verified_holder_name,
  DROP COLUMN verified_last4,
  DROP COLUMN verified_ifsc;
RESET ROLE;
