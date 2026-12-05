SET ROLE planext4u_media_owner;

LOCK TABLE media.assets, media.processing_jobs IN SHARE ROW EXCLUSIVE MODE;
DROP TRIGGER protect_ready_identity_document_processing ON media.processing_jobs;
DROP TRIGGER protect_ready_identity_document_asset ON media.assets;
DROP FUNCTION media.protect_ready_identity_document_processing();
DROP FUNCTION media.protect_ready_identity_document_asset();

RESET ROLE;
