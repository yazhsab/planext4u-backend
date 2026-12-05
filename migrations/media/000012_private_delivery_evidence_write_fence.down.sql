SET ROLE planext4u_media_owner;

SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));

DROP FUNCTION media.lock_unused_ready_delivery_signature(uuid,uuid,text,uuid,uuid);
DROP FUNCTION media.lock_delivery_signature_reference_proof(uuid,uuid,text,uuid,uuid);
DROP FUNCTION media.private_delivery_photo_reference_allowed(uuid,uuid,text,uuid,uuid);
DROP FUNCTION media.private_delivery_signature_reference_allowed(uuid,uuid,text,uuid,uuid);
DROP FUNCTION media.private_delivery_evidence_reference_allowed(uuid,uuid,text,uuid,uuid,text);
DROP VIEW media.private_delivery_signature_reference_guard_installed;
DROP TRIGGER protect_ready_delivery_signature_processing ON media.processing_jobs;
DROP TRIGGER protect_ready_delivery_signature_asset ON media.assets;
DROP FUNCTION media.protect_ready_delivery_signature_processing();
DROP FUNCTION media.protect_ready_delivery_signature_asset();

RESET ROLE;
